package slabs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/reedsolomon"
	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/mux/v3"
	"go.uber.org/zap"
	"golang.org/x/crypto/chacha20"
)

var errNotEnoughShards = errors.New("not enough shards")

const maxRepairRaceCandidates = 15

const defaultRecoveryChunkSize = 1 << 20

const (
	raceFactor = 1.5

	minRaceInterval = 200 * time.Millisecond
)

type slabDownload struct {
	root  types.Hash256
	index int
}

type slabRecovery struct {
	m        *Migrator
	slab     Slab
	required []bool
	rs       reedsolomon.Encoder
	log      *zap.Logger

	hostCosts map[types.PublicKey]types.Currency

	out [][]byte

	mu       sync.Mutex
	excluded map[types.PublicKey]struct{}
	lost     []Shard
}

func (m *Migrator) recoverShards(ctx context.Context, slab Slab, required []bool, hostCosts map[types.PublicKey]types.Currency, log *zap.Logger) (shards [][]byte, lost []Shard, err error) {
	if len(required) != len(slab.Sectors) {
		panic(fmt.Sprintf("slab %s has %d sectors but %d required flags", slab.ID, len(slab.Sectors), len(required)))
	}

	rs, err := reedsolomon.New(int(slab.MinShards), len(slab.Sectors)-int(slab.MinShards))
	if err != nil {

		log.Panic("failed to create reedsolomon encoder", zap.Error(err))
	}

	out := make([][]byte, len(slab.Sectors))
	for i, req := range required {
		if req {
			out[i] = make([]byte, proto.SectorSize)
		}
	}

	r := &slabRecovery{
		m:         m,
		slab:      slab,
		required:  required,
		rs:        rs,
		log:       log,
		hostCosts: hostCosts,
		out:       out,
		excluded:  make(map[types.PublicKey]struct{}),
	}

	chunkSize := m.recoveryChunkSize
	if chunkSize <= 0 || chunkSize > proto.SectorSize {
		chunkSize = proto.SectorSize
	}
	chunkSize -= chunkSize % proto.LeafSize
	if chunkSize == 0 {
		chunkSize = proto.LeafSize
	}

	numChunks := (proto.SectorSize + chunkSize - 1) / chunkSize

	spread := max(len(slab.Sectors)/int(slab.MinShards), 1)
	concurrency := min(spread, numChunks)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sema := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	fail := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

chunkLoop:
	for off := 0; off < proto.SectorSize; off += chunkSize {
		length := chunkSize
		if off+length > proto.SectorSize {
			length = proto.SectorSize - off
		}

		select {
		case <-ctx.Done():
			break chunkLoop
		case sema <- struct{}{}:
		}

		off, length := off, length
		wg.Go(func() {
			defer func() { <-sema }()
			if err := r.recoverChunk(ctx, uint64(off), uint64(length)); err != nil {
				fail(err)
			}
		})
	}
	wg.Wait()

	lost = r.lostShards()
	if firstErr != nil {
		return nil, lost, firstErr
	} else if ctx.Err() != nil {
		return nil, lost, ctx.Err()
	}
	return out, lost, nil
}

func (m *Migrator) raceInterval(length uint64) time.Duration {
	d := time.Duration(float64(m.hosts.ReadEstimate(length)) * raceFactor)
	if d < minRaceInterval {
		d = minRaceInterval
	}
	if d > m.shardTimeout {
		d = m.shardTimeout
	}
	return d
}

func (r *slabRecovery) recoverChunk(ctx context.Context, offset, length uint64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	m := r.m
	cols := make([][]byte, len(r.slab.Sectors))
	var downloaded atomic.Uint32

	slabHosts := make(map[types.PublicKey]slabDownload)
	candidates := make([]types.PublicKey, 0, len(r.slab.Sectors))
	r.mu.Lock()
	for i, sector := range r.slab.Sectors {
		if sector.HostKey == nil {
			continue
		} else if _, excluded := r.excluded[*sector.HostKey]; excluded {
			continue
		} else if _, exists := slabHosts[*sector.HostKey]; exists {
			continue
		}
		candidates = append(candidates, *sector.HostKey)
		slabHosts[*sector.HostKey] = slabDownload{
			root:  sector.Root,
			index: i,
		}
	}
	r.mu.Unlock()

	candidates = filterRepairCandidates(candidates, r.hostCosts, int(r.slab.MinShards), r.log)

	sema := make(chan struct{}, r.slab.MinShards)
	downloadShard := func(ctx context.Context, hostKey types.PublicKey, sector slabDownload, log *zap.Logger) error {
		defer func() {
			<-sema
		}()
		if ctx.Err() != nil {
			return ctx.Err()
		}

		start := time.Now()
		buf := bytes.NewBuffer(make([]byte, 0, length))
		if _, err := m.hosts.ReadSector(ctx, m.migrationAccountKey, hostKey, sector.root, buf, offset, length); err != nil {
			if isErrLostSector(err) {
				log.Debug("host reports sector lost or corrupt", zap.Duration("elapsed", time.Since(start)))

				r.markLost(hostKey, sector.root)
			} else if isErrNotEnoughFunds(err) {

				log.Debug("host refused read: insufficient account balance",
					zap.Duration("elapsed", time.Since(start)), zap.Stringer("hostKey", hostKey))
				r.exclude(hostKey)
			} else if !errors.Is(err, mux.ErrClosedStream) && !errors.Is(err, ctx.Err()) {
				log.Debug("failed to download shard", zap.Duration("elapsed", time.Since(start)), zap.Error(err))
			}
			return err
		}

		cols[sector.index] = buf.Bytes()
		if n := downloaded.Add(1); n >= uint32(r.slab.MinShards) {
			cancel()
		}
		return nil
	}

	var wg sync.WaitGroup
	failedCh := make(chan struct{}, r.slab.MinShards)
	spawnDownload := func(hostKey types.PublicKey, sector slabDownload, release func(), initial bool) {
		log := r.log.With(zap.Stringer("hostKey", hostKey), zap.Stringer("sectorRoot", sector.root), zap.Uint64("offset", offset))
		wg.Go(func() {
			defer release()
			timeoutCtx, timeoutCancel := context.WithTimeout(ctx, m.shardTimeout)
			defer timeoutCancel()
			start := time.Now()
			if err := downloadShard(timeoutCtx, hostKey, sector, log); err != nil {
				log.Debug("shard download failed", zap.Error(err))

				select {
				case failedCh <- struct{}{}:
				default:
				}

				switch {
				case timeoutCtx.Err() != nil && ctx.Err() == nil:

					log.Debug("demoting host for failed download", zap.Error(err))
					m.hosts.AddTimedOutRPC(hostKey, false, length, time.Since(start))
				case initial && ctx.Err() != nil:

					log.Debug("demoting host for failed download", zap.Error(err))
					m.hosts.AddFailedRPC(hostKey)
				}
			}
		})
	}

	initialHosts, releases, remaining := m.hosts.PickReads(candidates, int(r.slab.MinShards))
	if len(initialHosts) == 0 {
		return fmt.Errorf("only %d available sectors, minimum required: %d: %w", len(remaining), r.slab.MinShards, errNotEnoughShards)
	}

initialLoop:
	for i, hostKey := range initialHosts {
		select {
		case <-ctx.Done():
			for _, r := range releases[i:] {
				r()
			}
			break initialLoop
		case sema <- struct{}{}:
		}
		spawnDownload(hostKey, slabHosts[hostKey], releases[i], true)
	}

	raceInterval := m.raceInterval(length)
	timer := time.NewTimer(raceInterval)
	defer timer.Stop()
raceLoop:
	for downloaded.Load() < uint32(r.slab.MinShards) && len(remaining) > 0 {
		select {
		case <-ctx.Done():
			break raceLoop
		case <-failedCh:

		case <-timer.C:

			r.log.Debug("racing slow shards", zap.Uint32("downloaded", downloaded.Load()), zap.Uint32("required", uint32(r.slab.MinShards)), zap.Duration("raceInterval", raceInterval))
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(raceInterval)

		select {
		case sema <- struct{}{}:

			picked, pickReleases, rem := m.hosts.PickReads(remaining, 1)
			if len(picked) == 0 {
				break raceLoop
			}
			remaining = rem
			hostKey, release := picked[0], pickReleases[0]

			spawnDownload(hostKey, slabHosts[hostKey], release, false)
		case <-ctx.Done():
			break raceLoop
		}
	}

	wg.Wait()

	if downloaded.Load() < uint32(r.slab.MinShards) {
		return fmt.Errorf("downloaded %d sectors, minimum required: %d: %w", downloaded.Load(), r.slab.MinShards, errNotEnoughShards)
	}

	return r.reconstructChunk(offset, length, cols)
}

func (r *slabRecovery) reconstructChunk(offset, length uint64, cols [][]byte) error {

	counter := uint32(offset / proto.LeafSize)
	nonce := make([]byte, 24)
	for i, col := range cols {
		if col == nil {
			continue
		}
		nonce[0] = byte(i)
		c, _ := chacha20.NewUnauthenticatedCipher(r.slab.EncryptionKey[:], nonce)
		c.SetCounter(counter)
		c.XORKeyStream(col, col)
	}

	if err := r.rs.ReconstructSome(cols, r.required); err != nil {
		return fmt.Errorf("failed to reconstruct chunk at offset %d: %w", offset, err)
	}

	for i, req := range r.required {
		if !req {
			continue
		}
		copy(r.out[i][offset:offset+length], cols[i])
	}
	return nil
}

func (r *slabRecovery) markLost(hostKey types.PublicKey, root types.Hash256) {
	r.mu.Lock()
	r.excluded[hostKey] = struct{}{}
	r.lost = append(r.lost, Shard{Root: root, HostKey: hostKey})
	r.mu.Unlock()
}

func (r *slabRecovery) exclude(hostKey types.PublicKey) {
	r.mu.Lock()
	r.excluded[hostKey] = struct{}{}
	r.mu.Unlock()
}

func (r *slabRecovery) lostShards() []Shard {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lost
}

func isErrLostSector(err error) bool {
	return errors.Is(err, proto.ErrSectorNotFound) ||
		errors.Is(err, proto.ErrSectorCorrupt)
}

func isErrNotEnoughFunds(err error) bool {
	return err != nil && strings.Contains(err.Error(), proto.ErrNotEnoughFunds.Error())
}

func filterRepairCandidates(candidates []types.PublicKey, prices map[types.PublicKey]types.Currency, minShards int, log *zap.Logger) []types.PublicKey {
	if len(candidates) <= maxRepairRaceCandidates {
		return candidates
	}
	if minShards > maxRepairRaceCandidates {
		log.Debug("repair_cheap_filter_skipped: minShards exceeds the cheap-race cap, racing full candidate set",
			zap.Int("minShards", minShards),
			zap.Int("maxCandidates", maxRepairRaceCandidates),
			zap.Int("available", len(candidates)))
		return candidates
	}

	costOf := func(hk types.PublicKey) types.Currency {
		if p, ok := prices[hk]; ok {
			return p
		}
		return types.MaxCurrency
	}

	sorted := append([]types.PublicKey(nil), candidates...)
	sort.Slice(sorted, func(i, j int) bool {
		return costOf(sorted[i]).Cmp(costOf(sorted[j])) < 0
	})
	cheapest := sorted[:maxRepairRaceCandidates]

	log.Debug("repair_cheap_filter_applied",
		zap.Int("available", len(sorted)),
		zap.Int("selected", len(cheapest)),
		zap.Stringer("selectedMin", costOf(cheapest[0])),
		zap.Stringer("selectedMedian", costOf(cheapest[len(cheapest)/2])),
		zap.Stringer("selectedMax", costOf(cheapest[len(cheapest)-1])),
		zap.Stringer("availableMedian", costOf(sorted[len(sorted)/2])),
		zap.Stringer("availableMax", costOf(sorted[len(sorted)-1])))
	return cheapest
}
