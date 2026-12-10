package siastorage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	proto4 "go.sia.tech/core/rhp/v4"
	"go.sia.tech/coreutils/threadgroup"
	"go.sia.tech/indexd/slabs"
	"lukechampine.com/frand"
)

var (
	ErrEmptyObject = errors.New("empty object")

	ErrUploadClosed = errors.New("upload is closed")

	ErrUploadFinalized = errors.New("upload already finalized")
)

type (
	PackedUpload struct {
		dataShards   uint8
		parityShards uint8

		reader       *io.PipeReader
		writer       *io.PipeWriter
		objects      []packedObject
		slabKeys     *slabKeySource
		totalWritten int64

		result        packedResult
		resultAvailCh chan struct{}
		once          sync.Once

		tg *threadgroup.ThreadGroup
	}

	packedObject struct {
		offset   int64
		length   int64
		dataKey  [32]byte
		packedAt time.Time
	}

	packedResult struct {
		slabs []slabs.SlabSlice
		err   error
	}
)

func (u *PackedUpload) Add(ctx context.Context, r io.Reader) (int64, error) {

	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-u.resultAvailCh:
		if u.result.err != nil {
			return 0, u.result.err
		}
		return 0, ErrUploadFinalized
	default:
	}

	dataKey := frand.Entropy256()
	offset := u.totalWritten
	r = encryptV1(&dataKey, r, u.slabKeys, uint64(u.OptimalDataSize()), uint64(offset))

	done := make(chan struct{})
	addCtx, cancel, err := u.tg.AddContext(ctx)
	if err != nil {
		return 0, err
	}
	go func() {
		defer cancel()
		select {
		case <-done:
		case <-addCtx.Done():
			u.finish(nil, context.Cause(addCtx))
		}
	}()

	n, err := io.Copy(u.writer, r)
	close(done)
	u.totalWritten += n
	if err != nil {
		if errors.Is(err, io.ErrClosedPipe) {

			<-u.resultAvailCh
			if u.result.err != nil {
				return 0, u.result.err
			}
			return 0, ErrUploadFinalized
		}

		return 0, fmt.Errorf("failed to add object: %w", err)
	} else if n == 0 {
		return 0, ErrEmptyObject
	}

	u.objects = append(u.objects, packedObject{
		offset:   offset,
		length:   n,
		dataKey:  dataKey,
		packedAt: time.Now(),
	})
	return n, nil
}

func (u *PackedUpload) Close() error {
	_ = u.reader.Close()
	_ = u.writer.Close()
	u.tg.Stop()
	u.finish(nil, ErrUploadClosed)
	return nil
}

func (u *PackedUpload) Finalize(ctx context.Context) ([]Object, error) {

	_ = u.writer.Close()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-u.resultAvailCh:
		if u.result.err != nil {
			return nil, u.result.err
		}
	}

	slabSize := u.OptimalDataSize()
	objects := make([]Object, len(u.objects))
	for i, o := range u.objects {

		slabsStart, slabsEnd := o.slabRange(slabSize)
		if slabsEnd > int64(len(u.result.slabs)) {
			return nil, fmt.Errorf("packed upload incomplete: object %d references slab %d but only %d slabs uploaded", i, slabsEnd-1, len(u.result.slabs))
		}

		objects[i] = Object{
			dataKey:   o.dataKey[:],
			createdAt: o.packedAt,
			updatedAt: o.packedAt,
			slabs:     slices.Clone(u.result.slabs[slabsStart:slabsEnd]),
		}

		objects[i].slabs[0].Offset = uint32(o.offset % slabSize)
		if len(objects[i].slabs) > 1 {

			objects[i].slabs[0].Length = uint32(slabSize - int64(objects[i].slabs[0].Offset))
		}
		lastSlabIdx := len(objects[i].slabs) - 1
		lastSlabOffset := int64(objects[i].slabs[lastSlabIdx].Offset)
		objects[i].slabs[lastSlabIdx].Length = uint32(o.offset + o.length - (slabsEnd-1)*slabSize - lastSlabOffset)
	}

	return objects, nil
}

func (u *PackedUpload) Length() int64 {
	return u.totalWritten
}

func (u *PackedUpload) Remaining() int64 {
	slabSize := u.OptimalDataSize()
	if u.totalWritten == 0 {
		return slabSize
	}
	return (slabSize - (u.totalWritten % slabSize)) % slabSize
}

func (u *PackedUpload) OptimalDataSize() int64 {
	return int64(u.dataShards) * proto4.SectorSize
}

func (u *PackedUpload) finish(slabs []slabs.SlabSlice, err error) {
	_ = u.writer.Close()
	u.once.Do(func() {
		u.result = packedResult{slabs: slabs, err: err}
		close(u.resultAvailCh)
	})
}

func (o *packedObject) slabRange(slabSize int64) (start, end int64) {
	start = o.offset / slabSize
	end = (o.offset + o.length + slabSize - 1) / slabSize
	return
}

func (s *SDK) UploadPacked(opts ...UploadOption) (*PackedUpload, error) {

	uo, enc, err := newUploadOption(opts...)
	if err != nil {
		return nil, err
	}

	if err := s.refreshHosts(context.Background(), true); err != nil {
		return nil, fmt.Errorf("failed to refresh hosts at write start: %w", err)
	}

	reader, writer := io.Pipe()
	u := &PackedUpload{
		dataShards:   uo.dataShards,
		parityShards: uo.parityShards,

		reader: reader,
		writer: writer,

		slabKeys:      &slabKeySource{},
		resultAvailCh: make(chan struct{}),
		tg:            threadgroup.New(),
	}

	ctx, cancel, err := u.tg.AddContext(context.Background())
	if err != nil {
		return nil, err
	}

	slabCh := make(chan slabUpload, uo.maxBufferedSlabs)
	go func() {
		defer close(slabCh)
		s.uploadEncryptedSlabs(ctx, slabCh, reader, u.slabKeys, enc, uo)
	}()

	go func() {
		defer cancel()
		uploaded, err := collectSlabs(ctx, slabCh, uo)
		u.finish(uploaded, err)
	}()

	return u, nil
}
