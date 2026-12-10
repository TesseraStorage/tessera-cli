package slabs

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.sia.tech/core/types"
	"go.uber.org/zap"
)

type Shard struct {
	Root    types.Hash256   `json:"root"`
	HostKey types.PublicKey `json:"hostKey"`
}

func (m *Migrator) uploadShards(ctx context.Context, slab Slab, shards [][]byte, available []types.PublicKey, priority []int, log *zap.Logger) ([]Shard, error) {
	if len(slab.Sectors) != len(shards) {
		panic(fmt.Sprintf("slab %s has %d sectors but %d shards", slab.ID, len(slab.Sectors), len(shards)))
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var used sync.Map
	for _, sector := range slab.Sectors {
		if sector.HostKey != nil {
			used.Store(*sector.HostKey, struct{}{})
		}
	}

	available = m.hosts.Prioritize(available)
	var poolMu sync.Mutex

	pickHost := func() (types.PublicKey, func(), bool) {
		poolMu.Lock()
		defer poolMu.Unlock()
		host, release, remaining, ok := m.hosts.PickWrite(available)
		available = remaining
		return host, release, ok
	}

	type uploadItem struct {
		index    int
		priority int
	}
	items := make([]uploadItem, 0, len(shards))
	for i := range shards {
		if shards[i] == nil {
			continue
		}
		p := 1
		if priority != nil {
			p = priority[i]
		}
		items = append(items, uploadItem{index: i, priority: p})
	}
	scarce := len(items) > len(available)
	if scarce {
		slices.SortStableFunc(items, func(a, b uploadItem) int { return a.priority - b.priority })
	}
	concurrency := 10
	if scarce {
		concurrency = 1
	}

	var wg sync.WaitGroup
	sema := make(chan struct{}, concurrency)
	var migratedMu sync.Mutex
	migrated := make([]Shard, 0, len(shards))
top:
	for _, item := range items {
		i := item.index

		select {
		case <-ctx.Done():
			break top
		case sema <- struct{}{}:
			shard := shards[i]
			shardRoot := slab.Sectors[i].Root
			log := log.With(zap.Stringer("sectorRoot", shardRoot))
			wg.Go(func() {
				defer func() {
					<-sema
				}()
				for {
					if ctx.Err() != nil {
						return
					}
					hostKey, release, ok := pickHost()
					if !ok {
						log.Debug("no more hosts for migration")
						return
					}

					log := log.With(zap.Stringer("hostKey", hostKey))

					start := time.Now()
					timeoutCtx, timeoutCancel := context.WithTimeout(ctx, m.shardTimeout)
					result, err := m.hosts.WriteSector(timeoutCtx, m.migrationAccountKey, hostKey, shard)
					timedOut := timeoutCtx.Err() != nil
					timeoutCancel()
					release()
					if err != nil {
						elapsed := time.Since(start)
						log.Debug("failed to upload shard", zap.Duration("elapsed", elapsed), zap.Error(err))

						if timedOut && ctx.Err() == nil {
							log.Debug("demoting host for failed upload", zap.Error(err))
							m.hosts.AddTimedOutRPC(hostKey, true, uint64(len(shard)), elapsed)
						}
						continue
					} else if result.Root != shardRoot {

						cancel()
						log.Error("shard root mismatch after upload, user data corrupt", zap.Stringer("expected", shardRoot), zap.Stringer("actual", result.Root))
						return
					} else if _, existed := used.Swap(hostKey, struct{}{}); existed {
						log.Panic("host already used for another shard", zap.Stringer("hostKey", hostKey))
					}

					migratedMu.Lock()
					migrated = append(migrated, Shard{Root: shardRoot, HostKey: hostKey})
					migratedMu.Unlock()
					return
				}
			})
		}
	}
	wg.Wait()
	if len(migrated) == 0 {
		return nil, fmt.Errorf("no shards were uploaded during migration")
	}
	return migrated, nil
}
