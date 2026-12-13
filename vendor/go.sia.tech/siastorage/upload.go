package siastorage

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/reedsolomon"
	proto4 "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/slabs"
	"golang.org/x/crypto/chacha20"
)

const (
	maxHostAttempts = 3

	uploadTimeout = 90 * time.Second

	initialUploadInflight = 8
	minUploadInflight     = 2
)

type (
	shard struct {
		host types.PublicKey
		root types.Hash256

		index int
		err   error
	}

	slabUpload struct {
		encryptionKey [32]byte
		length        uint32

		shardsCh chan shard
		err      error
	}

	shardUpload struct {
		hosts      hostClient
		accountKey types.PrivateKey
		onProgress func(ShardProgress)

		encryptionKey [32]byte
		slabIndex     int

		limiter *inflightLimiter
		pool    *uploadPool

		commitment *commitment

		shardsCh chan shard

		waiting *changeCounter

		roster *hostRoster
		need   int
	}

	uploadOption struct {
		dataShards   uint8
		parityShards uint8

		maxBufferedSlabs int
		onProgress       func(ShardProgress)
		onHostDropout    func(HostDropout)
	}
)

type uploadPool struct {
	hosts hostClient

	mu             sync.Mutex
	available      []types.PublicKey
	attempts       map[types.PublicKey]int
	held           map[types.PublicKey]int
	pendingInitial int
}

func newUploadPool(hosts hostClient, candidates []types.PublicKey, pendingInitial int) *uploadPool {
	return &uploadPool{
		hosts:          hosts,
		available:      candidates,
		attempts:       make(map[types.PublicKey]int),
		pendingInitial: pendingInitial,
	}
}

func (p *uploadPool) pickInitial() (types.PublicKey, func(), int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pendingInitial == 0 {
		return types.PublicKey{}, nil, 0, false
	}
	p.pendingInitial--
	return p.pick()
}

func (p *uploadPool) pick() (types.PublicKey, func(), int, bool) {
	if len(p.available) <= p.pendingInitial {
		return types.PublicKey{}, nil, 0, false
	}
	host, release, remaining, ok := p.hosts.PickWrite(p.available)
	if !ok {
		return types.PublicKey{}, nil, 0, false
	}
	p.available = remaining
	p.attempts[host]++
	p.hold(host)
	return host, release, p.attempts[host], true
}

func (p *uploadPool) hold(host types.PublicKey) {
	if p.held == nil {
		p.held = make(map[types.PublicKey]int)
	}
	p.held[host]++
}

func (p *uploadPool) releaseHold(host types.PublicKey) {
	if p.held[host] == 0 {
		return
	}
	p.held[host]--
	if p.held[host] == 0 {
		delete(p.held, host)
	}
}

func (p *uploadPool) retry(host types.PublicKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseHold(host)
	p.available = append(p.available, host)
}

func (p *uploadPool) abandon(host types.PublicKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseHold(host)
}

func (p *uploadPool) admit(keys []types.PublicKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	have := make(map[types.PublicKey]struct{}, len(p.available))
	for _, h := range p.available {
		have[h] = struct{}{}
	}
	for _, h := range keys {
		if _, ok := have[h]; ok || p.held[h] > 0 {
			continue
		}
		have[h] = struct{}{}
		delete(p.attempts, h)
		p.available = append(p.available, h)
	}
}

func (p *uploadPool) swap(oldHost types.PublicKey, returnOld bool) (types.PublicKey, func(), int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseHold(oldHost)
	if returnOld {
		p.available = append(p.available, oldHost)
	}
	return p.pick()
}

func (p *uploadPool) pickRacer() (types.PublicKey, func(), int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pick()
}

func newUploadOption(opts ...UploadOption) (uploadOption, reedsolomon.Encoder, error) {
	uo := uploadOption{
		dataShards:   10,
		parityShards: 20,
	}
	for _, opt := range opts {
		opt(&uo)
	}

	if uo.maxBufferedSlabs < 0 {
		return uo, nil, fmt.Errorf("max buffered slabs must not be negative, got %d", uo.maxBufferedSlabs)
	}

	totalShards := int(uo.dataShards) + int(uo.parityShards)
	if err := slabs.ValidateECParams(int(uo.dataShards), totalShards); err != nil {
		return uo, nil, err
	}

	enc, err := reedsolomon.New(int(uo.dataShards), int(uo.parityShards))
	if err != nil {
		return uo, nil, fmt.Errorf("failed to create erasure coder: %w", err)
	}
	if uo.maxBufferedSlabs == 0 {
		uo.maxBufferedSlabs = defaultSlabsInMemory(totalShards)
	}

	uo.maxBufferedSlabs = clampBufferBudget(uo.maxBufferedSlabs, totalShards)

	return uo, enc, nil
}

func readSlab(r io.Reader, buf []byte) (int, error) {
	var n int
	for n < len(buf) {
		nn, err := r.Read(buf[n:])
		n += nn
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (s *SDK) uploadPlaintextSlabs(ctx context.Context, respCh chan slabUpload, r io.Reader, dataKey [32]byte, slabKeys *slabKeySource, enc reedsolomon.Encoder, uo uploadOption) {
	s.uploadSlabs(ctx, respCh, r, slabKeys, enc, uo, func(slabKey [32]byte, data []byte) {
		newV1CipherStream(&dataKey, &slabKey, 0).XORKeyStream(data, data)
	})
}

func (s *SDK) uploadEncryptedSlabs(ctx context.Context, respCh chan slabUpload, r io.Reader, slabKeys *slabKeySource, enc reedsolomon.Encoder, uo uploadOption) {
	s.uploadSlabs(ctx, respCh, r, slabKeys, enc, uo, func([32]byte, []byte) {})
}

func (s *SDK) uploadSlabs(ctx context.Context, respCh chan slabUpload, r io.Reader, slabKeys *slabKeySource, enc reedsolomon.Encoder, uo uploadOption, encrypt func(slabKey [32]byte, data []byte)) {

	dataShards := int(uo.dataShards)
	parityShards := int(uo.parityShards)
	totalShards := dataShards + parityShards
	dataSize := dataShards * proto4.SectorSize

	capacity := uo.maxBufferedSlabs * totalShards
	limiter := newInflightLimiter(initialUploadInflight, minUploadInflight, capacity, 1, s.log)

	waiting := newChangeCounter(0)
	roster := s.newUploadRoster(uo.onHostDropout)
	need := totalShards + uploadHostMargin

	send := func(su slabUpload) {
		select {
		case <-ctx.Done():
		case respCh <- su:
		}
	}

	for i := 0; ctx.Err() == nil; i++ {

		slabCommitment, ok := limiter.commit(ctx, totalShards)
		if !ok {
			return
		}

		candidates, err := s.candidatesForSlab(ctx, roster, totalShards, need)
		if err != nil {
			slabCommitment.releaseAll()
			send(slabUpload{err: fmt.Errorf("not enough hosts available to upload slab %d: %w", i, err)})
			return
		}

		buf := make([]byte, dataSize)
		n, err := readSlab(r, buf)
		last := err == io.EOF
		if err != nil && !last {
			slabCommitment.releaseAll()
			send(slabUpload{err: fmt.Errorf("failed to read slab %d: %w", i, err)})
			return
		} else if n == 0 {
			slabCommitment.releaseAll()
			return
		}

		su := shardUpload{
			hosts:         s.hosts,
			accountKey:    s.appKey,
			onProgress:    uo.onProgress,
			encryptionKey: slabKeys.key(i),
			slabIndex:     i,
			limiter:       limiter,
			pool:          newUploadPool(s.hosts, candidates, totalShards),
			commitment:    slabCommitment,
			shardsCh:      make(chan shard, totalShards),
			waiting:       waiting,
			roster:        roster,
			need:          need,
		}

		waiting.add(totalShards)

		buf = buf[:n]
		go func() {
			encrypt(su.encryptionKey, buf)
			shards := make([][]byte, totalShards)
			for j := range shards {
				shards[j] = make([]byte, proto4.SectorSize)
			}
			splitShards(shards[:dataShards], buf)
			if err := enc.Encode(shards); err != nil {

				waiting.add(-totalShards)
				su.commitment.releaseAll()
				su.shardsCh <- shard{err: fmt.Errorf("failed to encode slab %d shards: %w", su.slabIndex, err)}
				return
			}
			for shardIdx, data := range shards {
				go su.uploadShard(ctx, shardIdx, data)
			}
		}()

		send(slabUpload{
			encryptionKey: su.encryptionKey,
			length:        uint32(n),
			shardsCh:      su.shardsCh,
		})
		if last {
			return
		}
	}
}

func (su *shardUpload) uploadShard(ctx context.Context, shardIndex int, sector []byte) {

	defer su.commitment.releaseOne()

	nonce := make([]byte, 24)
	nonce[0] = byte(shardIndex)
	c, _ := chacha20.NewUnauthenticatedCipher(su.encryptionKey[:], nonce)
	c.XORKeyStream(sector, sector)

	var releaseOnce sync.Once
	releaseWaiting := func() { releaseOnce.Do(func() { su.waiting.add(-1) }) }
	defer releaseWaiting()

	releasePermit, ok := su.limiter.acquire(ctx)
	if !ok {
		su.shardsCh <- shard{index: shardIndex, err: ctx.Err()}
		return
	}

	releaseWaiting()

	initialHost, initialRelease, initialAttempts, ok := su.pool.pickInitial()
	if !ok {
		var herr error
		initialHost, initialRelease, initialAttempts, herr = su.waitHost(ctx)
		if herr != nil {
			releasePermit()
			su.shardsCh <- shard{index: shardIndex, err: herr}
			return
		}
	}

	shardCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type writeResult struct {
		host     types.PublicKey
		root     types.Hash256
		err      error
		elapsed  time.Duration
		canRetry bool
	}
	results := make(chan writeResult, 8)

	var initialDone atomic.Bool
	var active int
	launchWrite := func(host types.PublicKey, release func(), canRetry bool) {
		active++
		go func() {
			permit := su.limiter.sample()
			start := time.Now()
			root, err := writeSector(shardCtx, su.hosts, su.accountKey, host, sector, uploadTimeout)
			elapsed := time.Since(start)

			if shardCtx.Err() == nil {
				su.limiter.record(permit, elapsed, err == nil)
			}

			release()
			if host == initialHost {
				initialDone.Store(true)
			}

			if shardCtx.Err() != nil {
				if ctx.Err() == nil && canRetry {
					su.pool.retry(host)
				}
				return
			}
			select {
			case results <- writeResult{host, root, err, elapsed, canRetry}:
			case <-shardCtx.Done():

				if ctx.Err() == nil && canRetry {
					su.pool.retry(host)
				}
			}
		}()
	}

	launchWrite(initialHost, func() { initialRelease(); releasePermit() }, initialAttempts < maxHostAttempts)

	raceTimeout := time.Duration(float64(su.hosts.WriteEstimate(uint64(len(sector)))) * raceFactor)
	lastEvent := time.Now()

	for {

		waiting, idleCh := su.waiting.snapshot()
		var raceCh <-chan time.Time
		if waiting == 0 {

			raceCh = time.After(time.Until(lastEvent.Add(raceTimeout)))

			idleCh = nil
		}

		select {
		case <-ctx.Done():

			su.shardsCh <- shard{index: shardIndex, err: ctx.Err()}
			return

		case res := <-results:
			lastEvent = time.Now()
			if res.err == nil {

				cancel()

				if res.host != initialHost && !initialDone.Load() {
					su.hosts.AddFailedRPC(initialHost)
				}

				if su.onProgress != nil {
					su.onProgress(ShardProgress{
						HostKey:    res.host,
						SlabIndex:  su.slabIndex,
						ShardIndex: shardIndex,
						ShardSize:  uint64(len(sector)),
						Elapsed:    res.elapsed,
					})
				}
				su.shardsCh <- shard{
					index: shardIndex,
					host:  res.host,
					root:  res.root,
				}
				return
			}

			active--

			putBack := res.canRetry && !fatalHostErr(res.err)
			if !putBack {
				su.dropHost(res.host, res.err)
			}
			if active > 0 {
				if putBack {
					su.pool.retry(res.host)
				} else {
					su.pool.abandon(res.host)
				}
			} else {

				releasePermit, ok := su.limiter.acquire(ctx)
				if !ok {
					su.shardsCh <- shard{index: shardIndex, err: ctx.Err()}
					return
				}

				host, release, attempts, ok := su.pool.swap(res.host, putBack)
				if !ok {
					var herr error
					host, release, attempts, herr = su.waitHost(ctx)
					if herr != nil {
						releasePermit()
						su.shardsCh <- shard{index: shardIndex, err: herr}
						return
					}
				}
				launchWrite(host, func() { release(); releasePermit() }, attempts < maxHostAttempts)
			}

		case <-raceCh:
			lastEvent = time.Now()

			if su.waiting.load() != 0 {
				continue
			}

			if releasePermit, ok := su.limiter.tryAcquire(); ok {
				host, release, attempts, ok := su.pool.pickRacer()
				if !ok {
					releasePermit()
					continue
				}
				launchWrite(host, func() { release(); releasePermit() }, attempts < maxHostAttempts)
			}

		case <-idleCh:

		}
	}
}

func (s *SDK) candidatesForSlab(ctx context.Context, roster *hostRoster, total, need int) ([]types.PublicKey, error) {
	stalls := 0
	last := -1
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		queue, err := s.hosts.UploadQueue()
		if err != nil {
			return nil, fmt.Errorf("failed to get upload queue: %w", err)
		}
		candidates := make([]types.PublicKey, 0, queue.Available())
		for host := range queue.Iter() {
			candidates = append(candidates, host)
		}
		if roster != nil {
			candidates = roster.allow(candidates)
		}
		if len(candidates) == last {
			stalls++
		} else {
			stalls = 0
			last = len(candidates)
		}
		if stalls > 3 {
			if len(candidates) >= total {
				return candidates, nil
			}
			if roster == nil {
				return nil, fmt.Errorf("%d < %d", len(candidates), total)
			}
			return nil, roster.giveUpErr(total)
		}
		if len(candidates) >= total {
			if len(candidates) >= need || roster == nil {
				return candidates, nil
			}
			added, _, ferr := roster.replenish(ctx, need)
			if ferr != nil {
				return nil, ferr
			}
			if len(added) == 0 {
				return candidates, nil
			}
			continue
		}
		if roster == nil {
			return nil, fmt.Errorf("%d < %d", len(candidates), total)
		}
		added, wait, ferr := roster.replenish(ctx, need)
		if ferr != nil {
			return nil, ferr
		}
		if len(added) > 0 {
			continue
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		return nil, roster.giveUpErr(total)
	}
}

func (su *shardUpload) dropHost(host types.PublicKey, err error) {
	if su.roster == nil || err == nil {
		return
	}
	su.roster.penalize(host, su.slabIndex, err)
}

func (su *shardUpload) waitHost(ctx context.Context) (types.PublicKey, func(), int, error) {
	if su.roster == nil {
		return types.PublicKey{}, nil, 0, ErrNoMoreHosts
	}
	// Several shards can wait on the same cooled hosts. The first replenish
	// takes them; the others have to pick again after that admit, and they
	// also have to wait out a cooldown the margin check did not report.
	idle := 0
	for {
		if err := ctx.Err(); err != nil {
			return types.PublicKey{}, nil, 0, err
		}
		if host, release, attempts, ok := su.pool.pickRacer(); ok {
			return host, release, attempts, nil
		}
		added, wait, err := su.roster.replenish(ctx, su.need)
		if err != nil {
			return types.PublicKey{}, nil, 0, err
		}
		if len(added) > 0 {
			su.pool.admit(added)
			idle = 0
			continue
		}
		if wait == 0 {
			wait = su.roster.nextWait()
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return types.PublicKey{}, nil, 0, ctx.Err()
			case <-timer.C:
			}
			idle = 0
			continue
		}
		idle++
		if idle > 100 {
			total := su.need - uploadHostMargin
			if total < 1 {
				total = 1
			}
			return types.PublicKey{}, nil, 0, su.roster.giveUpErr(total)
		}
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return types.PublicKey{}, nil, 0, ctx.Err()
		case <-timer.C:
		}
	}
}

func collectSlabs(ctx context.Context, ch <-chan slabUpload, uo uploadOption) ([]slabs.SlabSlice, error) {
	totalShards := uo.dataShards + uo.parityShards
	var uploaded []slabs.SlabSlice

	for slab := range ch {
		if slab.err != nil {
			return nil, slab.err
		}

		sectors := make([]slabs.PinnedSector, totalShards)

		for range totalShards {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case shard := <-slab.shardsCh:
				if shard.err != nil {
					return nil, fmt.Errorf("failed to upload slab: shard upload failed: %w", shard.err)
				}
				sectors[shard.index] = slabs.PinnedSector{
					HostKey: shard.host,
					Root:    shard.root,
				}
			}
		}

		uploaded = append(uploaded, slabs.SlabSlice{
			Version:       1,
			EncryptionKey: slab.encryptionKey,
			MinShards:     uint(uo.dataShards),
			Sectors:       sectors,
			Offset:        0,
			Length:        slab.length,
		})
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return uploaded, nil
}
