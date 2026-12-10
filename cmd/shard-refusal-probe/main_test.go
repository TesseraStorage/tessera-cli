package main

import (
	"encoding/json"
	"errors"
	"os/user"
	"sync"
	"testing"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/siastorage"
)

// TestCollectorConcurrent drives the callbacks from many goroutines, as the
// SDK does when it recovers chunks in parallel. Run with -race.
func TestCollectorConcurrent(t *testing.T) {
	c := newCollector(time.Now())
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				hk := types.PublicKey{byte(i % 7)}
				c.failure(siastorage.ShardFailure{HostKey: hk, SlabIndex: i % 10, Kind: siastorage.ShardFailureOutOfFunds, Err: errors.New("x")})
				c.failure(siastorage.ShardFailure{HostKey: hk, SlabIndex: i % 10, Kind: siastorage.ShardFailureTransport})
				c.progress(siastorage.ShardProgress{})
				c.slabFailure(i%5, nil)
			}
		}(g)
	}
	wg.Wait()

	if c.shardsOK != 16*200 {
		t.Fatalf("shardsOK = %d", c.shardsOK)
	}
	// Out-of-funds is deduped per (slab, host): 10 slabs x 7 hosts, but
	// i%10 and i%7 only co-occur for 70 distinct pairs.
	if c.counts.OutOfFunds != 70 {
		t.Fatalf("out_of_funds = %d, want 70", c.counts.OutOfFunds)
	}
	if c.counts.Transport != 16*200 {
		t.Fatalf("transport = %d", c.counts.Transport)
	}
	if len(c.failedSlabs) != 5 {
		t.Fatalf("failed slabs = %v", c.failedSlabs)
	}
	for slab, hosts := range c.perSlabFunds {
		if len(hosts) != 7 {
			t.Fatalf("slab %d: %d distinct hosts refused, want 7", slab, len(hosts))
		}
	}
}

func TestEmptyListsAreArrays(t *testing.T) {
	c := newCollector(time.Now())
	b, err := json.Marshal(shardFailuresReport{Events: c.events, FailedSlabs: c.failedSlabs, InvalidReasons: []string{}, CycleBuckets: []cycleBucket{}, PerHost: []hostFailureCounts{}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"events", "failed_slabs", "invalid_reasons", "cycle_buckets", "per_host"} {
		if _, ok := m[k].([]any); !ok {
			t.Errorf("%s = %v, want []", k, m[k])
		}
	}
}

func TestConfigPathWithoutHome(t *testing.T) {
	t.Setenv("SIA_BENCHMARK_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	old := userCurrent
	defer func() { userCurrent = old }()
	userCurrent = func() (*user.User, error) { return &user.User{HomeDir: "/srv/probe"}, nil }
	if got, want := configPath(), "/srv/probe/.config/sia-benchmark/config.toml"; got != want {
		t.Fatalf("configPath() = %q, want %q", got, want)
	}
	t.Setenv("HOME", "/home/x")
	if got, want := configPath(), "/home/x/.config/sia-benchmark/config.toml"; got != want {
		t.Fatalf("configPath() with HOME = %q, want %q", got, want)
	}
}
