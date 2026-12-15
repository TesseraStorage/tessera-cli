// Command shard-refusal-probe downloads one object with the Tessera Go SDK
// (the same SDK the CLI ships) and writes a schema-2 shard-failure report.
//
// It is the funding controller's sensor: the report's
// peak_fund_refusals_per_slab is the only number a funding decision reads,
// and only when valid is true. Because it uses the CLI's own SDK, the host
// host selection and transfer behaviour it measures are the client's, not a second
// implementation's.
//
// Usage:
//
//	shard-refusal-probe profiles
//	shard-refusal-probe --profile acct605 download --object-key <hex> \
//	    --continue-on-slab-failure --shard-failures-report <path>
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.sia.tech/core/types"
	client "go.sia.tech/indexd/client/v2"
	"go.sia.tech/siastorage"
)

const (
	fundingCycle               = 120 * time.Second
	schemaVersion              = 2
	minShardsPerSlab           = 10
	maxTransportFailurePercent = 5
)

type profile struct {
	Indexer string
	AppKey  string
}

func configPath() string {
	if p := os.Getenv("SIA_BENCHMARK_CONFIG"); p != "" {
		return p
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "sia-benchmark", "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "sia-benchmark", "config.toml")
}

// readProfiles parses the small subset of TOML the benchmark config uses:
// [profiles.<name>] sections with indexer and app_key string values.
func readProfiles(path string) (map[string]profile, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	profiles := make(map[string]profile)
	var cur string
	for _, line := range strings.Split(string(buf), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			if name, ok := strings.CutPrefix(section, "profiles."); ok {
				cur = strings.Trim(name, `"`)
				profiles[cur] = profile{}
			} else {
				cur = ""
			}
			continue
		}
		if cur == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"`)
		switch strings.TrimSpace(k) {
		case "indexer":
			p := profiles[cur]
			p.Indexer = v
			profiles[cur] = p
		case "app_key":
			p := profiles[cur]
			p.AppKey = v
			profiles[cur] = p
		}
	}
	return profiles, nil
}

// parseAppKey accepts the 32-byte seed form the Rust benchmark stores and the
// 64-byte private-key form the CLI stores.
func parseAppKey(s string) (types.PrivateKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return types.PrivateKey{}, fmt.Errorf("app_key is not hex: %w", err)
	}
	switch len(b) {
	case 32:
		return types.NewPrivateKeyFromSeed(b), nil
	case 64:
		return types.PrivateKey(b), nil
	default:
		return types.PrivateKey{}, fmt.Errorf("app_key is %d bytes, want 32 or 64", len(b))
	}
}

type shardFailureEvent struct {
	HostKey             string `json:"host_key"`
	ShardIndex          int    `json:"shard_index"`
	SlabIndex           int    `json:"slab_index"`
	SinceDownloadStartM int64  `json:"since_download_start_ms"`
	FundingCycle        uint64 `json:"funding_cycle"`
	ElapsedM            int64  `json:"elapsed_ms"`
	Error               string `json:"error"`
	Kind                string `json:"kind"`
}

type cycleBucket struct {
	FundingCycle         uint64 `json:"funding_cycle"`
	RefusalCount         int    `json:"refusal_count"`
	DistinctHostsRefused int    `json:"distinct_hosts_refused"`
}

type failureCounts struct {
	OutOfFunds       int `json:"out_of_funds"`
	Transport        int `json:"transport"`
	HostRefusedOther int `json:"host_refused_other"`
	Unknown          int `json:"unknown"`
}

func (c *failureCounts) add(kind siastorage.ShardFailureKind) {
	switch kind {
	case siastorage.ShardFailureOutOfFunds:
		c.OutOfFunds++
	case siastorage.ShardFailureTransport:
		c.Transport++
	case siastorage.ShardFailureHostRefusedOther:
		c.HostRefusedOther++
	default:
		c.Unknown++
	}
}

type hostFailureCounts struct {
	HostKey string `json:"host_key"`
	failureCounts
}

type validityLimits struct {
	MinShardsAttempted         int `json:"min_shards_attempted"`
	MinShardsPerSlab           int `json:"min_shards_per_slab"`
	MaxTransportFailurePercent int `json:"max_transport_failure_percent"`
}

type shardFailuresReport struct {
	DownloadDurationM       int64               `json:"download_duration_ms"`
	TotalRefusals           int                 `json:"total_refusals"`
	DistinctHostsRefused    int                 `json:"distinct_hosts_refused"`
	PeakRefusalsPerSlab     int                 `json:"peak_refusals_per_slab"`
	PeakSlabIndex           *int                `json:"peak_slab_index"`
	CycleBuckets            []cycleBucket       `json:"cycle_buckets"`
	Events                  []shardFailureEvent `json:"events"`
	TotalSlabs              int                 `json:"total_slabs"`
	FailedSlabs             []int               `json:"failed_slabs"`
	SchemaVersion           int                 `json:"schema_version"`
	StartedAt               string              `json:"started_at"`
	FinishedAt              string              `json:"finished_at"`
	ObjectKey               string              `json:"object_key"`
	DownloadCompleted       bool                `json:"download_completed"`
	Valid                   bool                `json:"valid"`
	ExitCode                int                 `json:"exit_code"`
	InvalidReasons          []string            `json:"invalid_reasons"`
	Profile                 string              `json:"profile"`
	SDKCommit               string              `json:"sdk_commit,omitempty"`
	ShardsAttempted         int                 `json:"shards_attempted"`
	ShardsSucceeded         int                 `json:"shards_succeeded"`
	FailureCounts           failureCounts       `json:"failure_counts"`
	FundRefusalsTotal       int                 `json:"fund_refusals_total"`
	PeakFundRefusalsPerSlab int                 `json:"peak_fund_refusals_per_slab"`
	PeakFundSlabIndex       *int                `json:"peak_fund_slab_index"`
	PerHost                 []hostFailureCounts `json:"per_host"`
	Limits                  validityLimits      `json:"limits"`
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "profiles" {
		profiles, err := readProfiles(configPath())
		if err != nil {
			fmt.Fprintf(os.Stderr, "read profiles: %v\n", err)
			os.Exit(1)
		}
		names := make([]string, 0, len(profiles))
		for name := range profiles {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Println(name)
		}
		return
	}

	fs := flag.NewFlagSet("shard-refusal-probe", flag.ExitOnError)
	profileName := fs.String("profile", "", "benchmark profile name from the config")
	indexer := fs.String("indexer", "", "override the profile's indexer URL")
	appKeyHex := fs.String("app-key", "", "override the profile's app key (hex)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: shard-refusal-probe --profile <name> download --object-key <hex> [--continue-on-slab-failure] [--shard-failures-report <path>]\n")
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(1)
	}
	args := fs.Args()
	if len(args) == 0 || args[0] != "download" {
		fs.Usage()
		os.Exit(1)
	}

	dfs := flag.NewFlagSet("download", flag.ExitOnError)
	objectKey := dfs.String("object-key", "", "hex object key to download")
	reportPath := dfs.String("shard-failures-report", "", "write the shard-failure report here")
	continueOnSlabFailure := dfs.Bool("continue-on-slab-failure", false, "zero-fill a slab that misses min shards and keep going")
	maxBufferedChunks := dfs.Int("download-max-buffered-chunks", 0, "memory ceiling in chunks (0 = SDK default)")
	hostTimeout := dfs.Duration("host-timeout", 0, "per-host read timeout (0 = SDK default)")
	if err := dfs.Parse(args[1:]); err != nil {
		os.Exit(1)
	}
	if *objectKey == "" {
		fmt.Fprintln(os.Stderr, "download: --object-key is required")
		os.Exit(1)
	}

	var prof profile
	if *profileName != "" {
		profiles, err := readProfiles(configPath())
		if err != nil {
			fmt.Fprintf(os.Stderr, "read profiles: %v\n", err)
			os.Exit(1)
		}
		p, ok := profiles[*profileName]
		if !ok {
			fmt.Fprintf(os.Stderr, "profile %q not found in %s\n", *profileName, configPath())
			os.Exit(1)
		}
		prof = p
	}
	if *indexer != "" {
		prof.Indexer = *indexer
	}
	if *appKeyHex != "" {
		prof.AppKey = *appKeyHex
	}
	if prof.Indexer == "" || prof.AppKey == "" {
		fmt.Fprintln(os.Stderr, "need --profile or both --indexer and --app-key")
		os.Exit(1)
	}
	appKey, err := parseAppKey(prof.AppKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	var key types.Hash256
	if err := key.UnmarshalText([]byte(*objectKey)); err != nil {
		fmt.Fprintf(os.Stderr, "bad object key: %v\n", err)
		os.Exit(1)
	}

	ctx := context.Background()
	builder := siastorage.NewBuilder(prof.Indexer, siastorage.AppMetadata{
		Name:        "shard-refusal-probe",
		Description: "funding controller shard-refusal probe",
		ServiceURL:  prof.Indexer,
	})
	sdk, err := builder.SDK(appKey, siastorage.WithHostClient(func(hc siastorage.HostClient) siastorage.HostClient {
		if c, ok := hc.(*client.Client); ok {
			p := c.Provider()
			p.Q1, p.Q2 = true, true
		}
		return hc
	}))
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		os.Exit(1)
	}
	defer sdk.Close()

	obj, err := sdk.Object(ctx, key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "object: %v\n", err)
		os.Exit(1)
	}
	slabsList := obj.Slabs()
	if len(slabsList) == 0 {
		fmt.Fprintln(os.Stderr, "object has no slabs")
		os.Exit(1)
	}

	started := time.Now().UTC()
	startedAt := started.Format(time.RFC3339)

	var (
		events        []shardFailureEvent
		counts        failureCounts
		perHost       = make(map[string]*hostFailureCounts)
		perSlab       = make(map[int]int)
		perSlabFunds  = make(map[int]map[string]struct{})
		fundSeen      = make(map[string]struct{})
		failedSlabs   = []int{}
		failedSeen    = make(map[int]struct{})
		distinctHosts = make(map[string]struct{})
		shardsOK      int
		// The SDK fires these callbacks from every chunk's goroutines at
		// once, so every shared map/slice below is guarded. Without this a
		// run with many simultaneous failures dies with
		// "fatal error: concurrent map writes" (seen on 2026-12-15 with a
		// 3s host timeout, 166 events in flight).
		mu sync.Mutex
	)

	opts := []siastorage.DownloadOption{
		siastorage.WithDownloadShardFailures(func(f siastorage.ShardFailure) {
			mu.Lock()
			defer mu.Unlock()
			since := time.Since(started)
			hk := f.HostKey.String()
			kind := f.Kind.String()
			// One out-of-funds refusal per (slab, host), matching the
			// upstream dedupe in tessera-sdk.
			if f.Kind == siastorage.ShardFailureOutOfFunds {
				k := fmt.Sprintf("%d|%s", f.SlabIndex, hk)
				if _, dup := fundSeen[k]; dup {
					return
				}
				fundSeen[k] = struct{}{}
			}
			ev := shardFailureEvent{
				HostKey:             hk,
				ShardIndex:          f.ShardIndex,
				SlabIndex:           f.SlabIndex,
				SinceDownloadStartM: since.Milliseconds(),
				FundingCycle:        uint64(since / fundingCycle),
				ElapsedM:            f.Elapsed.Milliseconds(),
				Kind:                kind,
			}
			if f.Err != nil {
				ev.Error = f.Err.Error()
			}
			events = append(events, ev)
			perSlab[f.SlabIndex]++
			if f.Kind == siastorage.ShardFailureOutOfFunds {
				if perSlabFunds[f.SlabIndex] == nil {
					perSlabFunds[f.SlabIndex] = make(map[string]struct{})
				}
				perSlabFunds[f.SlabIndex][hk] = struct{}{}
			}
			counts.add(f.Kind)
			distinctHosts[hk] = struct{}{}
			if perHost[hk] == nil {
				perHost[hk] = &hostFailureCounts{HostKey: hk}
			}
			perHost[hk].add(f.Kind)
		}),
		siastorage.WithDownloadProgress(func(p siastorage.ShardProgress) {
			mu.Lock()
			shardsOK++
			mu.Unlock()
		}),
	}
	if *maxBufferedChunks > 0 {
		opts = append(opts, siastorage.WithDownloadMaxBufferedChunks(*maxBufferedChunks))
	}
	if *hostTimeout > 0 {
		opts = append(opts, siastorage.WithDownloadHostTimeout(*hostTimeout))
	}
	if *continueOnSlabFailure {
		opts = append(opts, siastorage.WithDownloadSkipFailedSlabs(), siastorage.WithDownloadSlabFailure(func(idx int, err error) {
			if _, ok := failedSeen[idx]; !ok {
				failedSeen[idx] = struct{}{}
				failedSlabs = append(failedSlabs, idx)
			}
		}))
	}

	rc, err := sdk.Download(obj, opts...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "download: %v\n", err)
		os.Exit(1)
	}
	aborted := false
	var total int64
	buf := make([]byte, 1<<20)
	for {
		n, rerr := rc.Read(buf)
		total += int64(n)
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			aborted = true
			break
		}
	}
	rc.Close()
	finished := time.Now().UTC()
	duration := finished.Sub(started)

	sort.Ints(failedSlabs)
	peakSlab, peakCount := 0, 0
	for slab, n := range perSlab {
		if n > peakCount || (n == peakCount && slab < peakSlab) {
			peakSlab, peakCount = slab, n
		}
	}
	peakFundSlab, peakFundCount := 0, 0
	for slab, hosts := range perSlabFunds {
		if len(hosts) > peakFundCount || (len(hosts) == peakFundCount && slab < peakFundSlab) {
			peakFundSlab, peakFundCount = slab, len(hosts)
		}
	}
	var peakSlabPtr, peakFundSlabPtr *int
	if peakCount > 0 {
		peakSlabPtr = &peakSlab
	}
	if peakFundCount > 0 {
		peakFundSlabPtr = &peakFundSlab
	}

	attempted := shardsOK + len(events)
	totalSlabs := len(slabsList)
	reasons := []string{}
	if aborted {
		reasons = append(reasons, "aborted")
	}
	if aborted || uint64(total) != obj.Size() {
		reasons = append(reasons, "incomplete")
	}
	if len(failedSlabs) > 0 {
		reasons = append(reasons, "failed_slabs")
	}
	if attempted > 0 && counts.Transport*100 >= attempted*maxTransportFailurePercent {
		reasons = append(reasons, "too_many_transport_errors")
	}
	if attempted < totalSlabs*minShardsPerSlab {
		reasons = append(reasons, "too_few_shards_attempted")
	}
	valid := len(reasons) == 0

	cycleHosts := make(map[uint64]map[string]struct{})
	cycleCounts := make(map[uint64]int)
	for _, ev := range events {
		cycleCounts[ev.FundingCycle]++
		if cycleHosts[ev.FundingCycle] == nil {
			cycleHosts[ev.FundingCycle] = make(map[string]struct{})
		}
		cycleHosts[ev.FundingCycle][ev.HostKey] = struct{}{}
	}
	buckets := make([]cycleBucket, 0, len(cycleCounts))
	for c, n := range cycleCounts {
		buckets = append(buckets, cycleBucket{FundingCycle: c, RefusalCount: n, DistinctHostsRefused: len(cycleHosts[c])})
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].FundingCycle < buckets[j].FundingCycle })

	perHostList := make([]hostFailureCounts, 0, len(perHost))
	for _, h := range perHost {
		perHostList = append(perHostList, *h)
	}
	sort.Slice(perHostList, func(i, j int) bool { return perHostList[i].HostKey < perHostList[j].HostKey })

	exitCode := 0
	if !valid {
		exitCode = 1
	}
	report := shardFailuresReport{
		DownloadDurationM:       duration.Milliseconds(),
		TotalRefusals:           len(events),
		DistinctHostsRefused:    len(distinctHosts),
		PeakRefusalsPerSlab:     peakCount,
		PeakSlabIndex:           peakSlabPtr,
		CycleBuckets:            buckets,
		Events:                  events,
		TotalSlabs:              totalSlabs,
		FailedSlabs:             failedSlabs,
		SchemaVersion:           schemaVersion,
		StartedAt:               startedAt,
		FinishedAt:              finished.Format(time.RFC3339),
		ObjectKey:               key.String(),
		DownloadCompleted:       !aborted && uint64(total) == obj.Size(),
		Valid:                   valid,
		ExitCode:                exitCode,
		InvalidReasons:          reasons,
		Profile:                 *profileName,
		SDKCommit:               os.Getenv("TESSERA_SDK_COMMIT"),
		ShardsAttempted:         attempted,
		ShardsSucceeded:         shardsOK,
		FailureCounts:           counts,
		FundRefusalsTotal:       counts.OutOfFunds,
		PeakFundRefusalsPerSlab: peakFundCount,
		PeakFundSlabIndex:       peakFundSlabPtr,
		PerHost:                 perHostList,
		Limits: validityLimits{
			MinShardsAttempted:         totalSlabs * minShardsPerSlab,
			MinShardsPerSlab:           minShardsPerSlab,
			MaxTransportFailurePercent: maxTransportFailurePercent,
		},
	}

	if *reportPath != "" {
		buf, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "marshal report: %v\n", err)
			os.Exit(1)
		}
		if err := os.WriteFile(*reportPath, buf, 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "write report: %v\n", err)
			os.Exit(1)
		}
	}

	fmt.Printf("object %s: %d slabs, %d shards succeeded, %d failures (%d out_of_funds)\n",
		key.String(), totalSlabs, shardsOK, len(events), counts.OutOfFunds)
	fmt.Printf("peak_refusals_per_slab=%d peak_fund_refusals_per_slab=%d failed_slabs=%d valid=%v\n",
		peakCount, peakFundCount, len(failedSlabs), valid)
	if duration > 0 {
		fmt.Printf("read %.2f GiB in %s (%.2f MiB/s)\n", float64(total)/(1<<30), duration.Round(time.Millisecond),
			float64(total)/duration.Seconds()/(1<<20))
	}
	if len(reasons) > 0 {
		fmt.Printf("invalid: %s\n", strings.Join(reasons, ", "))
	}
	if *reportPath != "" && exitCode != 0 {
		os.Exit(exitCode)
	}
}
