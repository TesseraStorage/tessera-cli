package siastorage

import (
	"bytes"
	"context"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/reedsolomon"
	proto4 "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/rhp/v4"
	"go.sia.tech/coreutils/threadgroup"
	"go.sia.tech/indexd/api"
	"go.sia.tech/indexd/api/appclient"
	"go.sia.tech/indexd/client/v2"
	"go.sia.tech/indexd/hosts"
	"go.sia.tech/indexd/slabs"
	"go.uber.org/zap"
	"golang.org/x/crypto/chacha20"
)

// pinBatchSize is the maximum number of slabs sent to the indexer in a
// single PinSlabs request. Lowered from 50 to 10: the indexer's app API has a
// 30s write timeout and a 50-slab batch measured 42-66s on a 640-slab object,
// so large uploads died with HTTP 502 mid-response. ~1.3s/slab keeps each batch
// inside the deadline; total pin time is unchanged.
const pinBatchSize = 10

type (
	HostClient interface {
		Prices(ctx context.Context, hostKey types.PublicKey) (prices proto4.HostPrices, err error)
		ReadSector(ctx context.Context, accountKey types.PrivateKey, hostKey types.PublicKey, root types.Hash256, w io.Writer, offset, length uint64) (rhp.RPCReadSectorResult, error)
		WriteSector(ctx context.Context, accountKey types.PrivateKey, hostKey types.PublicKey, data []byte) (rhp.RPCWriteSectorResult, error)

		AddFailedRPC(hostKey types.PublicKey)
		Prioritize(hosts []types.PublicKey) []types.PublicKey
		ReadEstimate(bytes uint64) time.Duration
		WriteEstimate(bytes uint64) time.Duration
		PickWrite(candidates []types.PublicKey) (host types.PublicKey, release func(), remaining []types.PublicKey, ok bool)
		TrackInflightRead(hostKey types.PublicKey) func()
		UploadQueue() (*client.HostQueue, error)
		Close() error
	}

	hostClient = HostClient

	appClient interface {
		Account(ctx context.Context, appKey types.PrivateKey) (resp appclient.AccountResponse, err error)

		Hosts(context.Context, types.PrivateKey, ...api.URLQueryParameterOption) ([]hosts.HostInfo, error)

		ObjectHosts(ctx context.Context, appKey types.PrivateKey, key types.Hash256) ([]hosts.HostInfo, error)

		CreateSharedObjectURL(ctx context.Context, appKey types.PrivateKey, objectID types.Hash256, encryptionKey []byte, validUntil time.Time) (string, error)
		SharedObject(ctx context.Context, sharedURL string) (slabs.SharedObject, []byte, error)

		ListObjects(ctx context.Context, appKey types.PrivateKey, cursor slabs.Cursor, limit int) ([]slabs.ObjectEvent, error)
		Object(ctx context.Context, appKey types.PrivateKey, key types.Hash256) (slabs.SealedObject, error)
		PinObject(ctx context.Context, appKey types.PrivateKey, obj slabs.SealedObject) error
		DeleteObject(ctx context.Context, appKey types.PrivateKey, key types.Hash256) error

		Slab(context.Context, types.PrivateKey, slabs.SlabID) (slabs.PinnedSlab, error)
		PinSlabs(context.Context, types.PrivateKey, ...slabs.SlabPinParams) ([]slabs.SlabID, error)
		UnpinSlab(context.Context, types.PrivateKey, slabs.SlabID) error
		PruneSlabs(context.Context, types.PrivateKey, ...api.URLQueryParameterOption) error
	}

	downloadOption struct {
		hostTimeout time.Duration

		maxBufferedChunks int
		offset            uint64
		length            uint64
		onProgress        func(ShardProgress)
		onFailure         func(ShardFailure)

		skipFailedSlabs bool

		onSlabFailure func(slabIndex int, err error)
	}

	ShardProgress struct {
		HostKey    types.PublicKey
		SlabIndex  int
		ShardIndex int
		ShardSize  uint64
		Elapsed    time.Duration
	}

	ShardFailureKind int

	ShardFailure struct {
		HostKey    types.PublicKey
		SlabIndex  int
		ShardIndex int
		Kind       ShardFailureKind
		Err        error
		Elapsed    time.Duration
	}

	UploadOption func(*uploadOption)

	DownloadOption func(*downloadOption)

	SDK struct {
		app   appClient
		hosts hostClient

		wrapHosts  func(HostClient) HostClient
		hostsCache *hostCache

		// rankHosts enables client/v2's rank ordering (Q1 egress for reads,
		// Q2 ingress for writes). Off by default; see WithHostRanking.
		rankHosts bool

		newHosts func(*hostCache) hostClient

		appKey types.PrivateKey

		tg  *threadgroup.ThreadGroup
		log *zap.Logger
	}
)

const (
	ShardFailureUnknown ShardFailureKind = iota

	ShardFailureOutOfFunds

	ShardFailureTransport

	ShardFailureHostRefusedOther
)

func (k ShardFailureKind) String() string {
	switch k {
	case ShardFailureOutOfFunds:
		return "out_of_funds"
	case ShardFailureTransport:
		return "transport"
	case ShardFailureHostRefusedOther:
		return "host_refused_other"
	default:
		return "unknown"
	}
}

func classifyReadErr(err error) ShardFailureKind {
	if err == nil {
		return ShardFailureUnknown
	}
	var rpcErr *proto4.RPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case proto4.ErrorCodePayment:
			return ShardFailureOutOfFunds
		case proto4.ErrorCodeTransport:
			return ShardFailureTransport
		default:
			return ShardFailureHostRefusedOther
		}
	}

	return ShardFailureTransport
}

var (
	ErrNotEnoughShards = errors.New("not enough shards")

	ErrNoMoreHosts = errors.New("no more hosts available")

	ErrHostFunds = errors.New("not enough funds")
)

type sectorDownload struct {
	index  int
	sector slabs.PinnedSector
}

func (s *SDK) downloadSlab(ctx context.Context, hc hostClient, slab slabs.SlabSlice, slabIndex, seq int, popped *changeCounter, limiter *inflightLimiter, timeout time.Duration, onProgress func(ShardProgress), onFailure func(ShardFailure)) ([][]byte, error) {
	if slab.MinShards == 0 {
		return nil, errors.New("invalid slab: min shards cannot be 0")
	} else if int(slab.MinShards) > len(slab.Sectors) {
		return nil, fmt.Errorf("invalid slab: min shards %d exceeds sector count %d", slab.MinShards, len(slab.Sectors))
	}

	slabSectors := make(map[types.PublicKey]sectorDownload)
	slabHosts := make([]types.PublicKey, 0, len(slab.Sectors))
	for i, sector := range slab.Sectors {
		if _, ok := slabSectors[sector.HostKey]; ok {

			continue
		}
		slabSectors[sector.HostKey] = sectorDownload{
			index:  i,
			sector: sector,
		}
		slabHosts = append(slabHosts, sector.HostKey)
	}

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		wg.Wait()
	}()

	offset, length := sectorRegion(slab)

	slabHosts = hc.Prioritize(slabHosts)

	if len(slabHosts) < int(slab.MinShards) {
		return nil, fmt.Errorf("slab has %d usable hosts, minimum required: %d: %w", len(slabHosts), slab.MinShards, ErrNotEnoughShards)
	}

	type result struct {
		index   int
		buf     []byte
		err     error
		hostKey types.PublicKey
		elapsed time.Duration
	}
	responseCh := make(chan result, len(slab.Sectors))
	var outstanding int
	tryDownloadSector := func(d sectorDownload) {
		outstanding++
		release := hc.TrackInflightRead(d.sector.HostKey)
		wg.Go(func() {
			defer release()
			permit := limiter.sample()
			timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			buf := bytes.NewBuffer(make([]byte, 0, length))
			start := time.Now()
			_, err := hc.ReadSector(timeoutCtx, s.appKey, d.sector.HostKey, d.sector.Root, buf, offset, length)
			elapsed := time.Since(start)

			if ctx.Err() == nil {
				limiter.record(permit, elapsed, err == nil)
			}
			select {
			case <-ctx.Done():
			case responseCh <- result{
				index:   d.index,
				buf:     buf.Bytes(),
				err:     err,
				hostKey: d.sector.HostKey,
				elapsed: elapsed,
			}:
			}

			if timeoutCtx.Err() != nil && ctx.Err() == nil {
				hc.AddFailedRPC(d.sector.HostKey)
			}
		})
	}

	initial := min(int(slab.MinShards)*3/2, len(slabHosts))
	for range initial {
		tryDownloadSector(slabSectors[slabHosts[0]])
		slabHosts = slabHosts[1:]
	}

	raceTimeout := time.Duration(float64(hc.ReadEstimate(length)) * raceFactor)
	lastEvent := time.Now()

	var successful int
	shards := make([][]byte, len(slab.Sectors))
	for {

		head, windowCh := popped.snapshot()
		eligible := len(slabHosts) > 0 && seq < head+raceWindow
		var raceCh <-chan time.Time
		if eligible {

			raceCh = time.After(time.Until(lastEvent.Add(raceTimeout)))

			windowCh = nil
		}

		select {
		case res := <-responseCh:
			lastEvent = time.Now()
			outstanding--
			if res.err == nil {

				shards[res.index] = res.buf
				successful++
				if successful <= int(slab.MinShards) && onProgress != nil {
					onProgress(ShardProgress{
						HostKey:    res.hostKey,
						SlabIndex:  slabIndex,
						ShardIndex: res.index,
						ShardSize:  uint64(len(res.buf)),
						Elapsed:    res.elapsed,
					})
				}
				if successful >= int(slab.MinShards) {

					return shards, nil
				}
			}

			rem := int(slab.MinShards) - successful
			if res.err != nil && onFailure != nil {

				onFailure(ShardFailure{
					HostKey:    res.hostKey,
					SlabIndex:  slabIndex,
					ShardIndex: res.index,
					Kind:       classifyReadErr(res.err),
					Err:        res.err,
					Elapsed:    res.elapsed,
				})
			}
			if outstanding+len(slabHosts) < rem {
				return nil, ErrNotEnoughShards
			}
			if res.err != nil && len(slabHosts) > 0 {
				tryDownloadSector(slabSectors[slabHosts[0]])
				slabHosts = slabHosts[1:]
			}

		case <-raceCh:
			lastEvent = time.Now()

			if len(slabHosts) > 0 {
				tryDownloadSector(slabSectors[slabHosts[0]])
				slabHosts = slabHosts[1:]
			}

		case <-windowCh:

		case <-ctx.Done():

			return nil, ctx.Err()
		}
	}
}

func (s *SDK) AppKey() types.PrivateKey {
	return s.appKey
}

func (s *SDK) Account(ctx context.Context) (appclient.AccountResponse, error) {
	return s.app.Account(ctx, s.appKey)
}

func (s *SDK) PruneSlabs(ctx context.Context, opts ...api.URLQueryParameterOption) error {
	return s.app.PruneSlabs(ctx, s.appKey, opts...)
}

func (s *SDK) DeleteObject(ctx context.Context, key types.Hash256) error {
	return s.app.DeleteObject(ctx, s.appKey, key)
}

func (s *SDK) Upload(ctx context.Context, obj *Object, r io.Reader, opts ...UploadOption) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := s.refreshHosts(ctx, true); err != nil {
		return fmt.Errorf("failed to refresh hosts at write start: %w", err)
	}

	uo, enc, err := newUploadOption(opts...)
	if err != nil {
		return err
	}

	if len(obj.dataKey) != 32 {
		return fmt.Errorf("invalid data key length: %d", len(obj.dataKey))
	}

	slabKeys := &slabKeySource{}

	slabsCh := make(chan slabUpload, uo.maxBufferedSlabs)
	go func() {
		defer close(slabsCh)
		s.uploadPlaintextSlabs(ctx, slabsCh, r, obj.UnsafeDataKey(), slabKeys, enc, uo)
	}()

	uploaded, err := collectSlabs(ctx, slabsCh, uo)
	if err != nil {
		return err
	}

	obj.slabs = append(obj.slabs, uploaded...)
	return nil
}

func (s *SDK) Download(obj Object, opts ...DownloadOption) (io.ReadCloser, error) {
	do, err := newDownloadOption(obj.Size(), opts...)
	if err != nil {
		return nil, err
	}

	if !do.normalizeRange(obj.Size()) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	if len(obj.dataKey) != 32 {
		return nil, fmt.Errorf("invalid data key length: %d", len(obj.dataKey))
	} else if err := validateSlabVersions((*[32]byte)(obj.dataKey), obj.slabs); err != nil {
		return nil, err
	}

	mapHosts, err := s.app.ObjectHosts(context.Background(), s.appKey, obj.ID())
	if err != nil {
		return nil, fmt.Errorf("failed to fetch object host map: %w", err)
	}
	scoped := newHostCache()
	scoped.updateHosts(mapHosts)
	hc := s.newHosts(scoped)

	return s.downloadReader(hc, (*[32]byte)(obj.dataKey), obj.slabs, do)
}

func (s *SDK) DownloadSharedObject(ctx context.Context, sharedURL string, opts ...DownloadOption) (io.ReadCloser, error) {
	obj, encryptionKey, err := s.app.SharedObject(ctx, sharedURL)
	if err != nil {
		return nil, err
	}

	do, err := newDownloadOption(obj.Size(), opts...)
	if err != nil {
		return nil, err
	}

	if !do.normalizeRange(obj.Size()) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	if len(encryptionKey) != 32 {
		return nil, fmt.Errorf("invalid encryption key length: %d", len(encryptionKey))
	}
	if err := validateSlabVersions((*[32]byte)(encryptionKey), obj.Slabs); err != nil {
		return nil, err
	}

	return s.downloadReader(s.hosts, (*[32]byte)(encryptionKey), obj.Slabs, do)
}

func (s *SDK) downloadReader(hc hostClient, key *[32]byte, ss []slabs.SlabSlice, do downloadOption) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancelCause(context.Background())
	chunks := newChunkDownloader(ctx, cancel, s, hc, key, ss, do)
	chunks.start()
	return &downloadStream{chunks: chunks}, nil
}

type downloadStream struct {
	chunks *chunkDownloader

	closed atomic.Bool

	cur []byte
	off int
}

func (d *downloadStream) release() {
	d.chunks.bufs.put(d.cur)
	d.cur = nil
	d.off = 0
}

func (d *downloadStream) fill() error {
	if d.closed.Load() {
		return io.ErrClosedPipe
	}
	if d.cur != nil {
		return nil
	}
	buf, err := d.chunks.nextChunk()
	if d.closed.Load() {
		if err == nil {
			d.chunks.bufs.put(buf)
		}
		return io.ErrClosedPipe
	}
	if err != nil {
		return err
	}
	d.cur, d.off = buf, 0
	return nil
}

func (d *downloadStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := d.fill(); err != nil {
		return 0, err
	}
	n := copy(p, d.cur[d.off:])
	d.off += n
	if d.off == len(d.cur) {
		d.release()
	}
	return n, nil
}

func (d *downloadStream) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for {
		if err := d.fill(); err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
		for d.off < len(d.cur) {
			p := d.cur[d.off:]
			n, err := w.Write(p)
			if n < 0 || n > len(p) {
				return total, fmt.Errorf("invalid Write count %d", n)
			}

			d.off += n
			total += int64(n)
			if d.off == len(d.cur) {
				d.release()
			}
			if err != nil {
				return total, err
			} else if n == 0 {
				return total, io.ErrShortWrite
			}
		}
	}
}

func (d *downloadStream) Close() error {
	if d.closed.Swap(true) {
		return nil
	}
	d.chunks.close()
	return nil
}

func newDownloadOption(objectSize uint64, opts ...DownloadOption) (downloadOption, error) {
	do := downloadOption{
		hostTimeout: 60 * time.Second,
		length:      objectSize,
	}
	for _, opt := range opts {
		opt(&do)
	}

	if do.maxBufferedChunks < 0 {
		return do, fmt.Errorf("max buffered chunks must not be negative, got %d", do.maxBufferedChunks)
	} else if do.maxBufferedChunks == 0 {
		do.maxBufferedChunks = defaultChunksInMemory()
	}

	do.maxBufferedChunks = clampBufferBudget(do.maxBufferedChunks, 1)

	return do, nil
}

func (do *downloadOption) normalizeRange(maxLength uint64) bool {
	if do.offset >= maxLength || do.length == 0 {
		return false
	}
	do.length = min(do.length, maxLength-do.offset)
	return true
}

func (s *SDK) Close() error {
	s.tg.Stop()
	return s.hosts.Close()
}

func (s *SDK) PinObject(ctx context.Context, obj Object) error {
	params := make([]slabs.SlabPinParams, len(obj.slabs))
	for i, slab := range obj.slabs {
		params[i] = slabs.SlabPinParams{
			Version:       slab.Version,
			EncryptionKey: slab.EncryptionKey,
			MinShards:     slab.MinShards,
			Sectors:       slab.Sectors,
		}
		if err := params[i].Validate(); err != nil {
			return fmt.Errorf("slab %d invalid: %w", i, err)
		}
	}

	for i := 0; i < len(params); i += pinBatchSize {
		end := min(i+pinBatchSize, len(params))

		var slabIDs []slabs.SlabID
		err := retryIndexer(ctx, func() error {
			var err error
			slabIDs, err = s.app.PinSlabs(ctx, s.appKey, params[i:end]...)
			return err
		})
		if err != nil {
			return fmt.Errorf("failed to pin slabs: %w", err)
		}

		for j, slab := range obj.slabs[i:end] {
			if expected := slab.Digest(); slabIDs[j] != expected {
				return fmt.Errorf("slab %d: pinned id %s does not match expected id %s", i+j, slabIDs[j], expected)
			}
		}
	}

	return retryIndexer(ctx, func() error {
		return s.app.PinObject(ctx, s.appKey, obj.Seal(s.appKey).SealedObject)
	})
}

func retryIndexer(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(pinRetryWindow)
	delay := pinRetryBase
	for {
		err := fn()
		if err == nil || !transientIndexerErr(ctx, err) {
			return err
		}
		if !time.Now().Add(delay).Before(deadline) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if delay < 30*time.Second {
			delay *= 2
		}
	}
}

const (
	initialDownloadInflight = 8
	minDownloadInflight     = 1

	initialChunkSize = 1 << 15

	maxChunkSize = 1 << 20
)

type chunkIter struct {
	slabs        []slabs.SlabSlice
	slabIdx      int
	offset       uint64
	objectOffset uint64
	remaining    uint64
	chunkSize    uint64
}

type chunkSlab struct {
	slab         slabs.SlabSlice
	slabIdx      int
	objectOffset uint64
}

func newChunkIter(ss []slabs.SlabSlice, offset, length uint64) *chunkIter {
	ci := &chunkIter{
		slabs:        ss,
		objectOffset: offset,
		remaining:    length,
		chunkSize:    initialChunkSize,
	}
	for ci.slabIdx < len(ci.slabs) {
		slabLength := uint64(ci.slabs[ci.slabIdx].Length)
		if offset < slabLength {
			break
		}
		offset -= slabLength
		ci.slabIdx++
	}
	ci.offset = offset
	return ci
}

func (ci *chunkIter) next() (chunkSlab, bool) {
	for ci.remaining > 0 && ci.slabIdx < len(ci.slabs) {
		slab := ci.slabs[ci.slabIdx]
		available := uint64(slab.Length) - ci.offset
		if available == 0 {
			ci.slabIdx++
			ci.offset = 0
			continue
		}
		chunkLen := min(available, ci.remaining, ci.chunkSize)
		chunk := slab
		chunk.Offset = slab.Offset + uint32(ci.offset)
		chunk.Length = uint32(chunkLen)
		result := chunkSlab{
			slab:         chunk,
			slabIdx:      ci.slabIdx,
			objectOffset: ci.objectOffset,
		}
		ci.offset += chunkLen
		ci.objectOffset += chunkLen
		if ci.offset >= uint64(slab.Length) {
			ci.offset = 0
			ci.slabIdx++
		}
		ci.remaining -= chunkLen
		ci.chunkSize = min(ci.chunkSize*2, maxChunkSize)
		return result, true
	}
	return chunkSlab{}, false
}

type recoveredChunk struct {
	shards   [][]byte
	skip     int
	writeLen int
}

func (s *SDK) recoverChunk(ctx context.Context, hc hostClient, chunk slabs.SlabSlice, slabIndex, seq int, popped *changeCounter, limiter *inflightLimiter, hostTimeout time.Duration, onProgress func(ShardProgress), onFailure func(ShardFailure)) (recoveredChunk, error) {
	shards, err := s.downloadSlab(ctx, hc, chunk, slabIndex, seq, popped, limiter, hostTimeout, onProgress, onFailure)
	if err != nil {
		return recoveredChunk{}, fmt.Errorf("failed to download slab: %w", err)
	}

	counter := chunk.Offset / (proto4.LeafSize * uint32(chunk.MinShards))
	var nonce [24]byte
	for i, shard := range shards {
		if shard == nil {
			continue
		}
		nonce[0] = byte(i)
		c, _ := chacha20.NewUnauthenticatedCipher(chunk.EncryptionKey[:], nonce[:])
		c.SetCounter(counter)
		c.XORKeyStream(shard, shard)
	}

	enc, err := reedsolomon.New(int(chunk.MinShards), len(shards)-int(chunk.MinShards))
	if err != nil {
		return recoveredChunk{}, fmt.Errorf("failed to create reedsolomon coder: %w", err)
	}
	if err := enc.ReconstructData(shards); err != nil {
		return recoveredChunk{}, fmt.Errorf("failed to reconstruct data shards: %w", err)
	}

	return recoveredChunk{
		shards:   shards[:int(chunk.MinShards)],
		skip:     int(chunk.Offset) % (proto4.LeafSize * int(chunk.MinShards)),
		writeLen: int(chunk.Length),
	}, nil
}

func slabCipherStream(dataKey *[32]byte, chunk chunkSlab) (cipher.Stream, error) {
	switch chunk.slab.Version {
	case 0:
		return newV0CipherStream(dataKey, chunk.objectOffset), nil
	case 1:
		return newV1CipherStream(dataKey, (*[32]byte)(&chunk.slab.EncryptionKey), uint64(chunk.slab.Offset)), nil
	default:
		return nil, fmt.Errorf("%w: %d", slabs.ErrUnsupportedSlabVersion, chunk.slab.Version)
	}
}

func validateSlabVersions(dataKey *[32]byte, ss []slabs.SlabSlice) error {
	for i, slab := range ss {
		if _, err := slabCipherStream(dataKey, chunkSlab{slab: slab}); err != nil {
			return fmt.Errorf("slab %d: %w", i, err)
		}
	}
	return nil
}

type chunkResult struct {
	index   int
	data    []byte
	err     error
	release func()
}

type chunkDownloader struct {
	s           *SDK
	ctx         context.Context
	cancel      context.CancelCauseFunc
	key         *[32]byte
	hc          hostClient
	hostTimeout time.Duration
	onProgress  func(ShardProgress)
	onFailure   func(ShardFailure)
	skipSlabs   bool
	onSlabFail  func(slabIndex int, err error)
	bufs        *chunkBufPool
	chunks      *chunkIter

	popped *changeCounter

	limiter *inflightLimiter
	results chan chunkResult

	once sync.Once
	done chan struct{}

	next      int
	completed map[int]chunkResult
	err       error
}

type chunkBufPool struct {
	pool sync.Pool
}

func newChunkBufPool() *chunkBufPool {
	return &chunkBufPool{pool: sync.Pool{New: func() any { return new([maxChunkSize]byte) }}}
}

func (p *chunkBufPool) get(n int) []byte {
	return p.pool.Get().(*[maxChunkSize]byte)[:n]
}

func (p *chunkBufPool) put(buf []byte) {
	p.pool.Put((*[maxChunkSize]byte)(buf[:maxChunkSize]))
}

func newChunkDownloader(ctx context.Context, cancel context.CancelCauseFunc, s *SDK, hc hostClient, key *[32]byte, ss []slabs.SlabSlice, do downloadOption) *chunkDownloader {

	scale := 1
	if len(ss) > 0 {
		scale = int(ss[0].MinShards)
	}
	return &chunkDownloader{
		s:           s,
		ctx:         ctx,
		cancel:      cancel,
		key:         key,
		hc:          hc,
		hostTimeout: do.hostTimeout,
		onProgress:  do.onProgress,
		onFailure:   do.onFailure,
		skipSlabs:   do.skipFailedSlabs,
		onSlabFail:  do.onSlabFailure,
		bufs:        newChunkBufPool(),
		chunks:      newChunkIter(ss, do.offset, do.length),
		popped:      newChangeCounter(0),
		limiter:     newInflightLimiter(initialDownloadInflight, minDownloadInflight, do.maxBufferedChunks, scale, s.log),
		results:     make(chan chunkResult, do.maxBufferedChunks),
		done:        make(chan struct{}),
		completed:   make(map[int]chunkResult),
	}
}

func (c *chunkDownloader) start() {
	c.once.Do(func() { go c.run() })
}

func (c *chunkDownloader) run() {
	var wg sync.WaitGroup
	defer close(c.done)
	defer close(c.results)
	defer wg.Wait()
	for index := 0; ; index++ {

		if c.ctx.Err() != nil {
			return
		}
		chunk, ok := c.chunks.next()
		if !ok {
			return
		}
		release, ok := c.limiter.acquire(c.ctx)
		if !ok {
			return
		}
		if index == 0 {
			c.deliverChunk(index, chunk, release)
			continue
		}
		wg.Go(func() {
			c.deliverChunk(index, chunk, release)
		})
	}
}

func (c *chunkDownloader) deliverChunk(index int, chunk chunkSlab, release func()) {
	data, err := c.recoverAndDecrypt(index, chunk)
	if err != nil {
		if c.skipSlabs {
			if c.onSlabFail != nil {
				c.onSlabFail(chunk.slabIdx, err)
			}
			data = c.bufs.get(int(chunk.slab.Length))
			err = nil
		} else {

			c.cancel(err)
		}
	}
	select {
	case c.results <- chunkResult{index: index, data: data, err: err, release: release}:
	case <-c.ctx.Done():
		release()
		if data != nil {
			c.bufs.put(data)
		}
	}
}

func (c *chunkDownloader) recoverAndDecrypt(seq int, chunk chunkSlab) ([]byte, error) {
	stream, err := slabCipherStream(c.key, chunk)
	if err != nil {
		return nil, err
	}
	rc, err := c.s.recoverChunk(c.ctx, c.hc, chunk.slab, chunk.slabIdx, seq, c.popped, c.limiter, c.hostTimeout, c.onProgress, c.onFailure)
	if err != nil {
		return nil, err
	}
	out := c.bufs.get(rc.writeLen)
	if err := stripedJoin(out, rc.shards, rc.skip); err != nil {
		c.bufs.put(out)
		return nil, err
	}
	stream.XORKeyStream(out, out)
	return out, nil
}

func (c *chunkDownloader) nextChunk() ([]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	c.start()
	c.popped.add(1)
	for {
		if r, ok := c.completed[c.next]; ok {
			delete(c.completed, c.next)
			r.release()
			if r.err != nil {
				return nil, c.fail(r.err)
			}
			c.next++
			return r.data, nil
		}
		r, ok := <-c.results
		if !ok {

			if c.err = context.Cause(c.ctx); c.err == nil {
				c.err = io.EOF
				c.cancel(nil)
			}
			return nil, c.err
		}
		c.completed[r.index] = r
	}
}

func (c *chunkDownloader) fail(err error) error {
	c.err = err
	if errors.Is(err, context.Canceled) {
		if cause := context.Cause(c.ctx); cause != nil {
			c.err = cause
		}
	}
	c.close()
	return c.err
}

func (c *chunkDownloader) close() {
	c.cancel(nil)

	c.start()
	<-c.done
}

func (s *SDK) fetchHosts(ctx context.Context) (all []hosts.HostInfo, _ error) {
	const batchSize = 100

	var exhausted bool
	for offset := 0; !exhausted; offset += batchSize {
		batch, err := s.app.Hosts(ctx, s.appKey, api.WithOffset(offset), api.WithLimit(batchSize))
		if err != nil {
			return nil, fmt.Errorf("failed to fetch hosts from indexer: %w", err)
		} else if len(batch) < batchSize {
			exhausted = true
		}
		all = append(all, batch...)
	}

	return all, nil
}

func (s *SDK) refreshHosts(ctx context.Context, forceWarmup bool) error {

	allHosts, err := s.fetchHosts(ctx)
	if err != nil {
		return err
	}

	var gfuCount int
	for _, host := range allHosts {
		if host.GoodForUpload {
			gfuCount++
		}
	}

	added := s.hostsCache.updateHosts(allHosts)
	s.log.Debug("hosts refreshed", zap.Int("hosts", len(allHosts)), zap.Int("new", len(added)), zap.Int("goodForUpload", gfuCount))

	if forceWarmup {
		hks := make([]types.PublicKey, len(allHosts))
		for i, host := range allHosts {
			hks[i] = host.PublicKey
		}
		return s.warmConnections(ctx, hks)
	}

	if len(added) > 0 {
		gfu := make([]types.PublicKey, 0, len(added))
		for _, host := range added {
			if host.GoodForUpload {
				gfu = append(gfu, host.PublicKey)
			}
		}
		if len(gfu) > 0 {
			return s.warmConnections(ctx, gfu)
		}
	}

	return nil
}

func (s *SDK) warmConnections(ctx context.Context, hks []types.PublicKey) error {
	var warmed atomic.Uint64

	var wg sync.WaitGroup
	sema := make(chan struct{}, 15)
	for _, hk := range hks {
		select {
		case <-ctx.Done():
			return nil
		case sema <- struct{}{}:
		}

		tCtx, tCancel, err := s.tg.AddContext(ctx)
		if err != nil {
			return err
		}

		wg.Add(1)
		go func(ctx context.Context, hk types.PublicKey) {
			defer func() {
				tCancel()
				wg.Done()
				<-sema
			}()
			pCtx, pCancel := context.WithTimeout(ctx, time.Second)
			_, err := s.hosts.Prices(pCtx, hk)
			pCancel()

			if err == nil {
				warmed.Add(1)
			}
		}(tCtx, hk)
	}

	wg.Wait()

	s.log.Debug("warmed up hosts", zap.Uint64("n", warmed.Load()))
	return nil
}

func sectorRegion(ss slabs.SlabSlice) (offset, length uint64) {
	minChunkSize := proto4.LeafSize * uint32(ss.MinShards)
	start := (ss.Offset / minChunkSize) * proto4.LeafSize
	end := ((ss.Offset + ss.Length) / minChunkSize) * proto4.LeafSize
	if (ss.Offset+ss.Length)%minChunkSize != 0 {
		end += proto4.LeafSize
	}
	return uint64(start), uint64(end - start)
}

func writeSector(ctx context.Context, client hostClient, accountKey types.PrivateKey, hostKey types.PublicKey, data []byte, timeout time.Duration) (types.Hash256, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := client.WriteSector(ctx, accountKey, hostKey, data)
	return result.Root, err
}

func WithRedundancy(dataShards, parityShards uint8) UploadOption {
	return func(uo *uploadOption) {
		uo.dataShards = dataShards
		uo.parityShards = parityShards
	}
}

func WithUploadMaxBufferedSlabs(maxBufferedSlabs int) UploadOption {
	return func(uo *uploadOption) {
		uo.maxBufferedSlabs = maxBufferedSlabs
	}
}

func WithUploadHostDropouts(fn func(HostDropout)) UploadOption {
	return func(uo *uploadOption) {
		uo.onHostDropout = fn
	}
}

func WithUploadProgress(fn func(ShardProgress)) UploadOption {
	return func(uo *uploadOption) {
		uo.onProgress = fn
	}
}

func WithDownloadHostTimeout(timeout time.Duration) DownloadOption {
	return func(do *downloadOption) {
		do.hostTimeout = timeout
	}
}

func WithDownloadMaxBufferedChunks(maxBufferedChunks int) DownloadOption {
	return func(do *downloadOption) {
		do.maxBufferedChunks = maxBufferedChunks
	}
}

func WithDownloadProgress(fn func(ShardProgress)) DownloadOption {
	return func(do *downloadOption) {
		do.onProgress = fn
	}
}

func WithDownloadSkipFailedSlabs() DownloadOption {
	return func(do *downloadOption) { do.skipFailedSlabs = true }
}

func WithDownloadSlabFailure(fn func(slabIndex int, err error)) DownloadOption {
	return func(do *downloadOption) { do.onSlabFailure = fn }
}

func WithDownloadShardFailures(fn func(ShardFailure)) DownloadOption {
	return func(do *downloadOption) {
		do.onFailure = fn
	}
}

func WithDownloadRange(offset, length uint64) DownloadOption {
	return func(do *downloadOption) {
		do.offset = offset
		do.length = length
	}
}

type Option func(*SDK)

func WithHostClient(fn func(HostClient) HostClient) Option {
	return func(s *SDK) {
		if fn == nil {
			return
		}
		s.wrapHosts = fn
	}
}

func WithLogger(log *zap.Logger) Option {
	return func(s *SDK) {
		s.log = log
	}
}

// WithHostRanking enables ordering hosts by the ranks indexd publishes: R1
// (egress) for downloads, R2 (ingress) for uploads. Failure rate still sorts
// first; ranks break ties and hosts without a rank fall through to throughput
// ordering. Default is off.
func WithHostRanking() Option {
	return func(s *SDK) {
		s.rankHosts = true
	}
}

func initSDK(appKey types.PrivateKey, app appClient, opts ...Option) (*SDK, error) {
	sdk := &SDK{
		appKey:     appKey,
		app:        app,
		hostsCache: newHostCache(),

		tg:  threadgroup.New(),
		log: zap.NewNop(),
	}
	for _, opt := range opts {
		opt(sdk)
	}

	prov := client.NewProvider(sdk.hostsCache)
	if sdk.rankHosts {
		prov.Q1, prov.Q2 = true, true
	}
	sdk.hosts = client.New(prov, sdk.log.Named("client"))

	if sdk.wrapHosts != nil {
		if wrapped := sdk.wrapHosts(sdk.hosts); wrapped != nil {
			sdk.hosts = wrapped
		}
	}

	if sdk.newHosts == nil {
		sdk.newHosts = func(store *hostCache) hostClient {
			prov := client.NewProvider(store)
			if sdk.rankHosts {
				prov.Q1, prov.Q2 = true, true
			}
			hc := hostClient(client.New(prov, sdk.log.Named("client")))
			if sdk.wrapHosts != nil {
				if wrapped := sdk.wrapHosts(hc); wrapped != nil {
					hc = wrapped
				}
			}
			return hc
		}
	}

	return sdk, nil
}
