package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/user"
	"runtime"
	"sync"
	"testing"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/api/appclient"
	"go.sia.tech/indexd/hosts"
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

func TestBuildFundRefusals(t *testing.T) {
	perSlab := map[int]map[string]struct{}{
		2: {"ed25519:bbb": {}, "ed25519:aaa": {}},
		0: {"ed25519:bbb": {}},
	}
	refusals, perHost := buildFundRefusals(perSlab)
	if len(refusals) != 3 || refusals[0].SlabIndex != 0 || refusals[0].HostKey != "ed25519:bbb" ||
		refusals[1].SlabIndex != 2 || refusals[1].HostKey != "ed25519:aaa" ||
		refusals[2].SlabIndex != 2 || refusals[2].HostKey != "ed25519:bbb" {
		t.Fatalf("refusals = %+v", refusals)
	}
	if len(perHost) != 2 || perHost[0].HostKey != "ed25519:aaa" || perHost[0].RefusalCount != 1 ||
		perHost[0].SlabIndexes[0] != 2 || perHost[1].HostKey != "ed25519:bbb" || perHost[1].RefusalCount != 2 ||
		perHost[1].SlabIndexes[0] != 0 || perHost[1].SlabIndexes[1] != 2 {
		t.Fatalf("perHost = %+v", perHost)
	}
	empty, emptyHosts := buildFundRefusals(map[int]map[string]struct{}{})
	if empty == nil || emptyHosts == nil || len(empty) != 0 || len(emptyHosts) != 0 {
		t.Fatalf("empty = %+v, emptyHosts = %+v", empty, emptyHosts)
	}
}

func TestEmptyListsAreArrays(t *testing.T) {
	c := newCollector(time.Now())
	refusals, fundPerHost := buildFundRefusals(c.perSlabFunds)
	b, err := json.Marshal(shardFailuresReport{
		Events: c.events, FailedSlabs: c.failedSlabs, InvalidReasons: []string{}, CycleBuckets: []cycleBucket{},
		PerHost: []hostFailureCounts{}, OutOfFundsRefusals: refusals, OutOfFundsPerHost: fundPerHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"events", "failed_slabs", "invalid_reasons", "cycle_buckets", "per_host", "out_of_funds_refusals", "out_of_funds_per_host"} {
		if _, ok := m[k].([]any); !ok {
			t.Errorf("%s = %v, want []", k, m[k])
		}
	}
}

func TestConfigPathWithoutHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("HOME and XDG paths are Unix-specific")
	}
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

func TestRandomGeoPoint(t *testing.T) {
	seen := map[[2]float64]bool{}
	for i := 0; i < 32; i++ {
		lat, lon, err := randomGeoPoint()
		if err != nil {
			t.Fatal(err)
		}
		if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
			t.Fatalf("geo out of range: lat=%f lon=%f", lat, lon)
		}
		seen[[2]float64{lat, lon}] = true
	}
	if len(seen) < 32 {
		t.Fatalf("expected 32 distinct geo points, got %d", len(seen))
	}
}

func TestFreshReaderProducesFreshBytes(t *testing.T) {
	a, err := newFreshReader()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newFreshReader()
	if err != nil {
		t.Fatal(err)
	}
	bufA := make([]byte, 4096)
	bufB := make([]byte, 4096)
	if _, err := io.ReadFull(a, bufA); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(b, bufB); err != nil {
		t.Fatal(err)
	}
	zeros := 0
	for i := range bufA {
		if bufA[i] == 0 {
			zeros++
		}
	}
	if zeros == len(bufA) {
		t.Fatal("fresh reader returned all zeros")
	}
	if string(bufA) == string(bufB) {
		t.Fatal("two fresh readers returned identical bytes")
	}
}

func TestSameHostSetAndOverlap(t *testing.T) {
	a := []string{"ed25519:1", "ed25519:2", "ed25519:3"}
	if !sameHostSet(a, []string{"ed25519:3", "ed25519:1", "ed25519:2"}) {
		t.Fatal("expected same host set")
	}
	if sameHostSet(a, []string{"ed25519:1", "ed25519:2"}) {
		t.Fatal("different sizes must not match")
	}
	if sameHostSet(a, []string{"ed25519:1", "ed25519:2", "ed25519:4"}) {
		t.Fatal("different membership must not match")
	}
	if got := hostOverlap(a, []string{"ed25519:2", "ed25519:3", "ed25519:4"}); got != 2 {
		t.Fatalf("overlap = %d, want 2", got)
	}
}

func TestRunStateRoundTrip(t *testing.T) {
	path := t.TempDir() + "/state.json"
	tray := make([]string, trayHostCount)
	for i := range tray {
		tray[i] = "ed25519:" + string(rune('a'+i%26)) + string(rune('0'+i/26))
	}
	st := runState{
		SchemaVersion:       schemaVersion,
		ObjectKey:           "aa",
		Slabs:               4,
		UploadedBytes:       4 * uploadSlabBytes,
		Profile:             "acct605",
		TrayHosts:           tray,
		TrayRequested:       trayHostCount,
		TrayGeo:             &geoPoint{Lat: 1.5, Lon: -2.5},
		TrayFetchedAt:       "2026-12-30T00:00:00Z",
		TrayPreviousOverlap: 3,
		UploadStartedAt:     "2026-12-30T00:00:01Z",
		UploadFinishedAt:    "2026-12-30T00:10:01Z",
		UploadDurationMs:    600000,
		UploadCompleted:     true,
	}
	if err := writeRunState(path, st); err != nil {
		t.Fatal(err)
	}
	got, err := readRunState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.ObjectKey != st.ObjectKey || got.Slabs != st.Slabs || len(got.TrayHosts) != trayHostCount ||
		got.TrayGeo == nil || got.TrayGeo.Lat != 1.5 || got.TrayGeo.Lon != -2.5 ||
		got.UploadDurationMs != 600000 || got.TrayPreviousOverlap != 3 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	// A short tray must be rejected.
	st.TrayHosts = tray[:10]
	if err := writeRunState(path, st); err != nil {
		t.Fatal(err)
	}
	if _, err := readRunState(path); err == nil {
		t.Fatal("expected error for short tray")
	}
}

func TestReportPhaseFields(t *testing.T) {
	started := time.Unix(1000, 0).UTC()
	report, _ := buildShardReport(types.Hash256{}, siastorage.NewEmptyObject(), downloadOutcome{
		started:  started,
		finished: started.Add(time.Second),
		duration: time.Second,
	}, reportBase{phaseMarkerEpoch: 940})
	if report.PhaseMarkerEpoch != 940 {
		t.Fatalf("phase_marker_epoch = %d, want 940", report.PhaseMarkerEpoch)
	}
	if report.PhaseOffsetS != 60 {
		t.Fatalf("phase_offset_s = %d, want 60", report.PhaseOffsetS)
	}
}

// A transient 5xx from the doorway (Cloudflare 502 on a slow hostfilter
// response) must not kill the probe run at the tray fetch: prepareFreshTray
// retries within its attempt budget.
func TestPrepareFreshTrayRetries5xx(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hosts" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		infos := make([]hosts.HostInfo, trayHostCount)
		for i := range infos {
			var pk types.PublicKey
			pk[0] = byte(i + 1)
			infos[i].PublicKey = pk
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(infos)
	}))
	defer srv.Close()

	ac := appclient.NewClient(srv.URL)
	tr, err := prepareFreshTray(context.Background(), ac, types.GeneratePrivateKey(), nil)
	if err != nil {
		t.Fatalf("prepareFreshTray: %v", err)
	}
	if len(tr.keys) != trayHostCount {
		t.Fatalf("got %d tray hosts, want %d", len(tr.keys), trayHostCount)
	}
	if calls != 2 {
		t.Fatalf("server saw %d requests, want 2 (one 502 then one 200)", calls)
	}
}

func TestIsTransient5xx(t *testing.T) {
	if !isTransient5xx(errors.New("failed to check app auth: unexpected status code 502: error code: 502")) {
		t.Fatal("502 not treated as transient")
	}
	if !isTransient5xx(errors.New("unexpected status code 503: busy")) {
		t.Fatal("503 not treated as transient")
	}
	if isTransient5xx(errors.New("unexpected status code 401: nope")) {
		t.Fatal("401 treated as transient")
	}
	if isTransient5xx(context.DeadlineExceeded) {
		t.Fatal("ctx deadline treated as transient")
	}
	if isTransient5xx(nil) {
		t.Fatal("nil treated as transient")
	}
}
