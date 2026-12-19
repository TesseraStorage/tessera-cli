// Command shard-refusal-probe downloads one object with the Tessera Go SDK
// (the same SDK and settings the CLI ships) and writes a schema-3
// shard-failure report.
//
// Schema 3 lists every distinct out-of-funds refusal as a (slab, host) pair
// and groups them per host. The denominator is the full-shard read count:
// total_slabs * min_shards_per_slab. pass is true only when the report is
// valid and there were zero out-of-funds refusals. The legacy schema-2 peak
// fields remain for fundingcontrol compatibility. Because the probe uses
// the CLI's own SDK, including the CLI's host-hints setting (see
// internal/hosthints), the host choice and transfer behaviour it measures are
// the client's, not a second implementation's.
//
// The exit status is 0 when the report is valid and 1 otherwise, whether or
// not a report file was requested.
//
// Usage:
//
//	shard-refusal-probe profiles
//	shard-refusal-probe --profile <name> download --object-key <hex> \
//	    [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]
//
// The app key comes from the profile, --app-key-file <path>,
// $SHARD_PROBE_APP_KEY, or --app-key (last resort: argv is visible to other
// local users).
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/siastorage"

	"github.com/TesseraStorage/tessera-cli/internal/hosthints"
)

// appKeyEnv supplies the app key without putting it on the command line.
const appKeyEnv = "SHARD_PROBE_APP_KEY"

const (
	fundingCycle               = 120 * time.Second
	schemaVersion              = 3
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
	if err != nil || home == "" {
		// systemd system units run without $HOME; fall back to the account
		// database so a timer-driven run finds the same config as a shell.
		u, uerr := userCurrent()
		if uerr != nil || u.HomeDir == "" {
			return ""
		}
		home = u.HomeDir
	}
	return filepath.Join(home, ".config", "sia-benchmark", "config.toml")
}

// userCurrent is os/user.Current, replaceable in tests.
var userCurrent = user.Current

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

type outOfFundsRefusal struct {
	SlabIndex int    `json:"slab_index"`
	HostKey   string `json:"host_key"`
}

type hostFundRefusals struct {
	HostKey      string `json:"host_key"`
	RefusalCount int    `json:"refusal_count"`
	SlabIndexes  []int  `json:"slab_indexes"`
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
	FullShardReads          int                 `json:"full_shard_reads"`
	OutOfFundsRefusals      []outOfFundsRefusal `json:"out_of_funds_refusals"`
	OutOfFundsDistinctHosts int                 `json:"out_of_funds_distinct_hosts"`
	OutOfFundsPerHost       []hostFundRefusals  `json:"out_of_funds_per_host"`
	OutOfFundsPerFullShard  float64             `json:"out_of_funds_per_full_shard_read"`
	Pass                    bool                `json:"pass"`
}

// collector accumulates the SDK's download callbacks. The SDK may call them
// concurrently (chunks are recovered in parallel), so every method holds mu.
type collector struct {
	mu            sync.Mutex
	started       time.Time
	events        []shardFailureEvent
	counts        failureCounts
	perHost       map[string]*hostFailureCounts
	perSlab       map[int]int
	perSlabFunds  map[int]map[string]struct{}
	fundSeen      map[string]struct{}
	failedSlabs   []int
	failedSeen    map[int]struct{}
	distinctHosts map[string]struct{}
	shardsOK      int
}

func newCollector(started time.Time) *collector {
	return &collector{
		started:       started,
		events:        []shardFailureEvent{},
		perHost:       make(map[string]*hostFailureCounts),
		perSlab:       make(map[int]int),
		perSlabFunds:  make(map[int]map[string]struct{}),
		fundSeen:      make(map[string]struct{}),
		failedSlabs:   []int{},
		failedSeen:    make(map[int]struct{}),
		distinctHosts: make(map[string]struct{}),
	}
}

func (c *collector) failure(f siastorage.ShardFailure) {
	c.mu.Lock()
	defer c.mu.Unlock()
	since := time.Since(c.started)
	hk := f.HostKey.String()
	// One out-of-funds refusal per (slab, host), matching the upstream
	// dedupe in tessera-sdk.
	if f.Kind == siastorage.ShardFailureOutOfFunds {
		k := fmt.Sprintf("%d|%s", f.SlabIndex, hk)
		if _, dup := c.fundSeen[k]; dup {
			return
		}
		c.fundSeen[k] = struct{}{}
	}
	ev := shardFailureEvent{
		HostKey:             hk,
		ShardIndex:          f.ShardIndex,
		SlabIndex:           f.SlabIndex,
		SinceDownloadStartM: since.Milliseconds(),
		FundingCycle:        uint64(since / fundingCycle),
		ElapsedM:            f.Elapsed.Milliseconds(),
		Kind:                f.Kind.String(),
	}
	if f.Err != nil {
		ev.Error = f.Err.Error()
	}
	c.events = append(c.events, ev)
	c.perSlab[f.SlabIndex]++
	if f.Kind == siastorage.ShardFailureOutOfFunds {
		if c.perSlabFunds[f.SlabIndex] == nil {
			c.perSlabFunds[f.SlabIndex] = make(map[string]struct{})
		}
		c.perSlabFunds[f.SlabIndex][hk] = struct{}{}
	}
	c.counts.add(f.Kind)
	c.distinctHosts[hk] = struct{}{}
	if c.perHost[hk] == nil {
		c.perHost[hk] = &hostFailureCounts{HostKey: hk}
	}
	c.perHost[hk].add(f.Kind)
}

func (c *collector) progress(siastorage.ShardProgress) {
	c.mu.Lock()
	c.shardsOK++
	c.mu.Unlock()
}

func (c *collector) slabFailure(idx int, _ error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.failedSeen[idx]; !ok {
		c.failedSeen[idx] = struct{}{}
		c.failedSlabs = append(c.failedSlabs, idx)
	}
}

// buildFundRefusals flattens per-slab out-of-funds host sets into sorted
// (slab, host) rows and per-host groupings. Input sets are already deduped
// per pair by failure.
func buildFundRefusals(perSlab map[int]map[string]struct{}) ([]outOfFundsRefusal, []hostFundRefusals) {
	refusals := []outOfFundsRefusal{}
	slabs := make([]int, 0, len(perSlab))
	for slab := range perSlab {
		slabs = append(slabs, slab)
	}
	sort.Ints(slabs)
	for _, slab := range slabs {
		hosts := make([]string, 0, len(perSlab[slab]))
		for hk := range perSlab[slab] {
			hosts = append(hosts, hk)
		}
		sort.Strings(hosts)
		for _, hk := range hosts {
			refusals = append(refusals, outOfFundsRefusal{SlabIndex: slab, HostKey: hk})
		}
	}
	byHost := make(map[string][]int)
	for _, r := range refusals {
		byHost[r.HostKey] = append(byHost[r.HostKey], r.SlabIndex)
	}
	hostKeys := make([]string, 0, len(byHost))
	for hk := range byHost {
		hostKeys = append(hostKeys, hk)
	}
	sort.Strings(hostKeys)
	perHost := make([]hostFundRefusals, 0, len(hostKeys))
	for _, hk := range hostKeys {
		slabs := byHost[hk]
		sort.Ints(slabs)
		perHost = append(perHost, hostFundRefusals{HostKey: hk, RefusalCount: len(slabs), SlabIndexes: slabs})
	}
	return refusals, perHost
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
	appKeyHex := fs.String("app-key", "", "override the profile's app key (hex); prefer --app-key-file or $"+appKeyEnv)
	appKeyFile := fs.String("app-key-file", "", "read the app key (hex) from this file")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: shard-refusal-probe [--profile <name>] [--indexer <url>] [--app-key-file <path>] download --object-key <hex> [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]\n")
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
	hintsFlag := dfs.String("host-hints", "", "on|off; default: the CLI default, overridden by $"+hosthints.EnvVar)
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
	if v := strings.TrimSpace(os.Getenv(appKeyEnv)); v != "" {
		prof.AppKey = v
	}
	if *appKeyFile != "" {
		b, err := os.ReadFile(*appKeyFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read app key file: %v\n", err)
			os.Exit(1)
		}
		prof.AppKey = strings.TrimSpace(string(b))
	}
	if *appKeyHex != "" {
		prof.AppKey = *appKeyHex
	}
	if prof.Indexer == "" || prof.AppKey == "" {
		fmt.Fprintln(os.Stderr, "need --profile, or --indexer plus an app key (--app-key-file, $"+appKeyEnv+" or --app-key)")
		os.Exit(1)
	}
	hints := hosthints.Enabled(false, os.Getenv)
	if *hintsFlag != "" {
		on, ok := hosthints.Parse(*hintsFlag)
		if !ok {
			fmt.Fprintln(os.Stderr, "download: --host-hints expects on or off")
			os.Exit(1)
		}
		hints = on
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
		Description: "Tessera download check",
		ServiceURL:  prof.Indexer,
	})
	sdk, err := builder.SDK(appKey, hosthints.Options(hints)...)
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

	col := newCollector(started)
	opts := []siastorage.DownloadOption{
		siastorage.WithDownloadShardFailures(col.failure),
		siastorage.WithDownloadProgress(col.progress),
	}
	if *maxBufferedChunks > 0 {
		opts = append(opts, siastorage.WithDownloadMaxBufferedChunks(*maxBufferedChunks))
	}
	if *hostTimeout > 0 {
		opts = append(opts, siastorage.WithDownloadHostTimeout(*hostTimeout))
	}
	if *continueOnSlabFailure {
		opts = append(opts, siastorage.WithDownloadSkipFailedSlabs(), siastorage.WithDownloadSlabFailure(col.slabFailure))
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

	// Callbacks still in flight after Close must not race the report.
	col.mu.Lock()
	events, counts, perHost, perSlab, perSlabFunds := col.events, col.counts, col.perHost, col.perSlab, col.perSlabFunds
	failedSlabs, distinctHosts, shardsOK := col.failedSlabs, col.distinctHosts, col.shardsOK
	col.mu.Unlock()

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
	fullShardReads := totalSlabs * minShardsPerSlab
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
	if attempted < fullShardReads {
		reasons = append(reasons, "too_few_shards_attempted")
	}
	valid := len(reasons) == 0
	refusals, fundPerHost := buildFundRefusals(perSlabFunds)
	fundRate := 0.0
	if fullShardReads > 0 {
		fundRate = float64(counts.OutOfFunds) / float64(fullShardReads)
	}
	passed := valid && counts.OutOfFunds == 0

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
			MinShardsAttempted:         fullShardReads,
			MinShardsPerSlab:           minShardsPerSlab,
			MaxTransportFailurePercent: maxTransportFailurePercent,
		},
		FullShardReads:          fullShardReads,
		OutOfFundsRefusals:      refusals,
		OutOfFundsDistinctHosts: len(fundPerHost),
		OutOfFundsPerHost:       fundPerHost,
		OutOfFundsPerFullShard:  fundRate,
		Pass:                    passed,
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
	fmt.Printf("full_shard_reads=%d out_of_funds_distinct_hosts=%d out_of_funds_per_full_shard_read=%.6f pass=%v\n",
		fullShardReads, len(fundPerHost), fundRate, passed)
	if duration > 0 {
		fmt.Printf("read %.2f GiB in %s (%.2f MiB/s)\n", float64(total)/(1<<30), duration.Round(time.Millisecond),
			float64(total)/duration.Seconds()/(1<<20))
	}
	fmt.Printf("host_hints=%v\n", hints)
	if len(reasons) > 0 {
		fmt.Printf("invalid: %s\n", strings.Join(reasons, ", "))
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}
