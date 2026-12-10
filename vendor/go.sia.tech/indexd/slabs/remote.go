package slabs

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/chain"
	client "go.sia.tech/indexd/client/v2"
	"go.sia.tech/indexd/hosts"
	"go.uber.org/zap"
)

const (
	remoteMigrationInterval = time.Minute

	maxBackoffShift = 5

	resultReportTimeout = 5 * time.Minute

	remoteRequestTimeout = 5 * time.Minute

	resultReportGroupSize = 100

	resultReportInterval = 30 * time.Second
)

type (
	Primary interface {
		MigrationBatch(ctx context.Context, cursor int64, limit int) (MigrationBatch, error)
		ApplyMigrationResults(ctx context.Context, results []MigrationResult) error

		ReportRepairEvents(ctx context.Context, events []RepairEvent) error
	}

	RemoteMigrator struct {
		primary             Primary
		migrationAccountKey types.PrivateKey

		workers  int
		interval time.Duration

		hostWrapper func(HostClient) HostClient

		repairBuf *RepairEventBuffer

		log *zap.Logger
	}

	RemoteMigratorOption func(*RemoteMigrator)
)

func WithRemoteWorkers(n int) RemoteMigratorOption {
	return func(rm *RemoteMigrator) {
		if n <= 0 {
			panic("remote workers must be positive")
		}
		rm.workers = n
	}
}

func WithRemoteInterval(d time.Duration) RemoteMigratorOption {
	return func(rm *RemoteMigrator) {
		if d <= 0 {
			panic("remote interval must be positive")
		}
		rm.interval = d
	}
}

func WithRemoteHostWrapper(fn func(HostClient) HostClient) RemoteMigratorOption {
	return func(rm *RemoteMigrator) {
		rm.hostWrapper = fn
	}
}

func WithRemoteRepairBuffer(buf *RepairEventBuffer) RemoteMigratorOption {
	return func(rm *RemoteMigrator) {
		rm.repairBuf = buf
	}
}

func NewRemoteMigrator(primary Primary, migrationAccountKey types.PrivateKey, log *zap.Logger, opts ...RemoteMigratorOption) *RemoteMigrator {
	if log == nil {
		log = zap.NewNop()
	}
	rm := &RemoteMigrator{
		primary:             primary,
		migrationAccountKey: migrationAccountKey,
		workers:             runtime.NumCPU(),
		interval:            remoteMigrationInterval,
		log:                 log,
	}
	for _, opt := range opts {
		opt(rm)
	}
	return rm
}

func (rm *RemoteMigrator) Run(ctx context.Context) {
	store := newCachedHostStore()
	var hc HostClient = client.New(client.NewProvider(store), rm.log.Named("client"))
	if rm.hostWrapper != nil {
		hc = rm.hostWrapper(hc)
	}
	type closer interface{ Close() error }
	if c, ok := hc.(closer); ok {
		defer c.Close()
	}
	migrator := NewMigrator(hc, rm.migrationAccountKey, rm.log)

	failedPasses := 0
	for {
		executed, migrated, err := rm.runPass(ctx, store, migrator)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			rm.log.Error("migration pass failed", zap.Error(err))
		}

		rm.reportRepairEvents(ctx)

		if executed > 0 {
			if migrated > 0 {
				failedPasses = 0
			} else {
				failedPasses++
			}
		}

		interval := rm.interval
		if failedPasses > 0 {
			interval = rm.interval << min(failedPasses, maxBackoffShift)
			rm.log.Warn("pass didn't persist a single migrated sector, backing off",
				zap.Int("consecutivePasses", failedPasses), zap.Duration("interval", interval))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (rm *RemoteMigrator) runPass(ctx context.Context, store *cachedHostStore, migrator *Migrator) (executed, migrated int, _ error) {

	batchSize := migrationSlabsPerWorker * rm.workers

	store.clear()

	passCtx, cancelPass := context.WithCancel(ctx)
	defer cancelPass()

	type migrationJob struct {
		slab  Slab
		state MigrationState
	}
	slabCh := make(chan migrationJob, rm.workers)

	resultCh := make(chan MigrationResult, batchSize)
	var wg sync.WaitGroup
	for range rm.workers {
		wg.Go(func() {
			for job := range slabCh {
				res, _ := migrator.MigrateSlab(passCtx, job.slab, job.state)

				resultCh <- res
			}
		})
	}
	go func() {
		wg.Wait()
		close(resultCh)
	}()

	var producerErr error
	go func() {
		defer close(slabCh)
		var cursor int64
		for {
			rm.log.Debug("fetching migration batch", zap.Int64("cursor", cursor), zap.Int("limit", batchSize))
			fetchCtx, cancel := context.WithTimeout(passCtx, remoteRequestTimeout)
			batch, err := rm.primary.MigrationBatch(fetchCtx, cursor, batchSize)
			cancel()
			if err != nil {
				if passCtx.Err() == nil {
					producerErr = fmt.Errorf("failed to fetch migration batch: %w", err)
				}
				return
			}
			rm.log.Debug("fetched migration batch", zap.Int("slabs", len(batch.Slabs)), zap.Int64("cursor", cursor), zap.Int64("nextCursor", batch.NextCursor))

			store.merge(batch.State.Hosts)

			for _, slab := range batch.Slabs {
				select {
				case slabCh <- migrationJob{slab: slab, state: batch.State}:
				case <-passCtx.Done():
					return
				}
			}

			if batch.NextCursor == 0 {
				return
			}
			cursor = batch.NextCursor
		}
	}()

	var reportErr error
	reporting := false
	reportDoneCh := make(chan error, 1)
	inFlightSectors := 0
	pending := make([]MigrationResult, 0, resultReportGroupSize)

	countSectors := func(results []MigrationResult) (n int) {
		for _, res := range results {
			n += len(res.Migrated)
		}
		return
	}
	startReport := func() {
		if len(pending) == 0 || reporting || reportErr != nil {
			return
		}
		group := pending
		pending = nil
		reporting, inFlightSectors = true, countSectors(group)
		go func() {
			reportDoneCh <- rm.reportResults(group)
		}()
	}
	finishReport := func(err error) {
		reporting = false
		if err != nil {
			if reportErr == nil {
				reportErr = fmt.Errorf("failed to report migration results: %w", err)
				cancelPass()
			}
			return
		}
		migrated += inFlightSectors
	}

	flushTicker := time.NewTicker(resultReportInterval)
	defer flushTicker.Stop()
collect:
	for {
		select {
		case res, ok := <-resultCh:
			if !ok {
				break collect
			}
			executed++
			pending = append(pending, res)
			if len(pending) >= resultReportGroupSize {
				startReport()
			}
		case err := <-reportDoneCh:
			finishReport(err)
			startReport()
		case <-flushTicker.C:
			startReport()
		}
	}

	if reporting {
		finishReport(<-reportDoneCh)
	}
	if len(pending) > 0 {
		if err := rm.reportResults(pending); err != nil {
			if reportErr == nil {
				reportErr = fmt.Errorf("failed to report migration results: %w", err)
			} else {
				rm.log.Error("dropping unreported migration results", zap.Int("results", len(pending)), zap.Error(err))
			}
		} else {
			migrated += countSectors(pending)
		}
	}

	if reportErr != nil {
		return executed, migrated, reportErr
	}
	if producerErr != nil {
		return executed, migrated, producerErr
	}

	return executed, migrated, ctx.Err()
}

func (rm *RemoteMigrator) reportResults(results []MigrationResult) error {
	if len(results) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), resultReportTimeout)
	defer cancel()
	return rm.primary.ApplyMigrationResults(ctx, results)
}

func (rm *RemoteMigrator) reportRepairEvents(ctx context.Context) {
	if rm.repairBuf == nil {
		return
	}
	events := rm.repairBuf.Drain()
	if len(events) == 0 {
		return
	}
	reportCtx, cancel := context.WithTimeout(context.Background(), resultReportTimeout)
	defer cancel()
	if err := rm.primary.ReportRepairEvents(reportCtx, events); err != nil {
		if ctx.Err() == nil {
			rm.log.Warn("failed to report repair events to primary, cost data for this batch is lost",
				zap.Int("events", len(events)), zap.Error(err))
		}
	}
}

type cachedHostStore struct {
	mu    sync.RWMutex
	hosts map[types.PublicKey]hosts.Host
}

func newCachedHostStore() *cachedHostStore {
	return &cachedHostStore{hosts: make(map[types.PublicKey]hosts.Host)}
}

func (s *cachedHostStore) merge(usableHosts []hosts.Host) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, host := range usableHosts {
		s.hosts[host.PublicKey] = host
	}
}

func (s *cachedHostStore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.hosts)
}

func (s *cachedHostStore) Addresses(hostKey types.PublicKey) ([]chain.NetAddress, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.hosts[hostKey]
	if !ok {
		return nil, hosts.ErrNotFound
	}
	return h.Addresses, nil
}

func (s *cachedHostStore) Usable(hostKey types.PublicKey) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.hosts[hostKey]
	return ok && h.IsGood(), nil
}

func (s *cachedHostStore) UsableHosts() ([]hosts.HostInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var infos []hosts.HostInfo
	for _, h := range s.hosts {
		infos = append(infos, hosts.HostInfo{
			PublicKey:     h.PublicKey,
			Addresses:     h.Addresses,
			CountryCode:   h.CountryCode,
			Latitude:      h.Latitude,
			Longitude:     h.Longitude,
			GoodForUpload: h.GoodForUpload(),
		})
	}
	return infos, nil
}
