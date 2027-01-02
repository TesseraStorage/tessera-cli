// Command shard-refusal-probe uploads/downloads one object with the Tessera
// Go SDK (the same SDK and settings the CLI ships) and writes a shard-failure
// report.
//
// The "run" subcommand is the LDP acceptance probe: every run draws a fresh
// random geo point, asks hostfilter for a fresh 40-host tray for that point
// (GET /hosts?lat=&lon=&limit=40), uploads a fresh random object pinned to
// that tray, then downloads the same fresh object from the same tray. The
// report records the tray host keys, the geo point and the tray fetch time.
// The previous run's probe object is deleted after a completed run so only
// the newest probe object remains on the account.
//
// The "run" subcommand can also be split into "run --upload-only --state
// <file>" and "run --download-only --state <file>" so a wrapper can wait for a
// fresh funding pass between the upload and the download; --phase-marker-epoch
// records the marker the download was phased to. Without the split flags it
// uploads and downloads in one pass as before.
//
// The "download" subcommand remains for one fixed object (the legacy
// baseline): it downloads the object and reports the same schema-3 fields.
//
// Report schema 4 is schema 3 plus the tray/geo/upload fields; pass is still
// true only when the report is valid and there were zero out-of-funds
// refusals.
//
// The exit status is 0 when the report is valid and 1 otherwise, whether or
// not a report file was requested.
//
// Usage:
//
//	shard-refusal-probe profiles
//	shard-refusal-probe --profile <name> run --slabs 640 \
//	    [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]
//	shard-refusal-probe --profile <name> run --upload-only --state <path> --slabs 640 \
//	    [--shard-failures-report <path>] [--host-hints on|off]
//	shard-refusal-probe --profile <name> run --download-only --state <path> [--phase-marker-epoch <unix>] \
//	    [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]
//	shard-refusal-probe --profile <name> download --object-key <hex> \
//	    [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]
//
// The app key comes from the profile, --app-key-file <path>,
// $SHARD_PROBE_APP_KEY, or --app-key (last resort: argv is visible to other
// local users).
package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/api"
	"go.sia.tech/indexd/api/appclient"
	"go.sia.tech/siastorage"

	"github.com/TesseraStorage/tessera-cli/internal/hosthints"
)

// appKeyEnv supplies the app key without putting it on the command line.
const appKeyEnv = "SHARD_PROBE_APP_KEY"

const (
	fundingCycle               = 120 * time.Second
	schemaVersion              = 4
	minShardsPerSlab           = 10
	maxTransportFailurePercent = 5

	// trayHostCount is the fixed per-client tray size the probe requests and
	// verifies: exactly 40 hosts, mirroring a real client's tray.
	trayHostCount = 40

	// uploadDataShards/uploadParityShards match the SDK/CLI default 10+20 EC
	// parameters. A slab carries uploadDataShards * 4 MiB = 40 MiB of data.
	uploadDataShards   = 10
	uploadParityShards = 20
	uploadSlabBytes    = uploadDataShards * (4 << 20)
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

// resolveProfile builds the effective profile from --profile, overrides and
// environment, preserving the legacy precedence.
func resolveProfile(profileName, indexer, appKeyHex, appKeyFile string) (profile, error) {
	var prof profile
	if profileName != "" {
		profiles, err := readProfiles(configPath())
		if err != nil {
			return profile{}, fmt.Errorf("read profiles: %w", err)
		}
		p, ok := profiles[profileName]
		if !ok {
			return profile{}, fmt.Errorf("profile %q not found in %s", profileName, configPath())
		}
		prof = p
	}
	if indexer != "" {
		prof.Indexer = indexer
	}
	if v := strings.TrimSpace(os.Getenv(appKeyEnv)); v != "" {
		prof.AppKey = v
	}
	if appKeyFile != "" {
		b, err := os.ReadFile(appKeyFile)
		if err != nil {
			return profile{}, fmt.Errorf("read app key file: %w", err)
		}
		prof.AppKey = strings.TrimSpace(string(b))
	}
	if appKeyHex != "" {
		prof.AppKey = appKeyHex
	}
	if prof.Indexer == "" || prof.AppKey == "" {
		return profile{}, fmt.Errorf("need --profile, or --indexer plus an app key (--app-key-file, $%s or --app-key)", appKeyEnv)
	}
	return prof, nil
}

type geoPoint struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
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

	// Run-mode additions (schema 4): the fresh upload and the fresh geo tray.
	FreshObject        bool      `json:"fresh_object,omitempty"`
	UploadStartedAt    string    `json:"upload_started_at,omitempty"`
	UploadFinishedAt   string    `json:"upload_finished_at,omitempty"`
	UploadDurationM    int64     `json:"upload_duration_ms,omitempty"`
	UploadCompleted    bool      `json:"upload_completed,omitempty"`
	UploadedBytes      uint64    `json:"uploaded_bytes,omitempty"`
	DownloadStartedAt  string    `json:"download_started_at,omitempty"`
	DownloadFinishedAt string    `json:"download_finished_at,omitempty"`
	TrayHosts          []string  `json:"tray_hosts,omitempty"`
	TrayRequested      int       `json:"tray_requested_hosts,omitempty"`
	TrayGeo            *geoPoint `json:"tray_geo,omitempty"`
	TrayFetchedAt      string    `json:"tray_fetched_at,omitempty"`
	// TrayExpiresAt is empty until hostfilter explicitly returns the tray's
	// expiration time; the probe only uses one tray per run. Kept in the
	// report schema without omitempty so the field is visible when present.
	TrayExpiresAt string `json:"tray_expires_at"`
	// TrayPreviousOverlap is how many hosts in this tray also appeared in the
	// previous probe report's tray (a fresh tray must not be the same set).
	TrayPreviousOverlap int `json:"tray_previous_overlap,omitempty"`
	// PhaseMarkerEpoch is the funding_pass_marker.finished_at (unix seconds)
	// the download was phased to by the wrapper (--phase-marker-epoch).
	PhaseMarkerEpoch       int64    `json:"phase_marker_epoch,omitempty"`
	PhaseOffsetS           int64    `json:"phase_offset_s,omitempty"`
	DeletedPreviousObjects []string `json:"deleted_previous_objects,omitempty"`
	CleanupErrors          []string `json:"cleanup_errors,omitempty"`
}

// runState is the handoff between "run --upload-only" and "run --download-only":
// everything the download stage needs to read the same fresh object from the
// same fresh tray and still write a full schema-4 report.
type runState struct {
	SchemaVersion       int       `json:"schema_version"`
	ObjectKey           string    `json:"object_key"`
	Slabs               int       `json:"slabs"`
	UploadedBytes       uint64    `json:"uploaded_bytes"`
	Profile             string    `json:"profile"`
	TrayHosts           []string  `json:"tray_hosts"`
	TrayRequested       int       `json:"tray_requested_hosts"`
	TrayGeo             *geoPoint `json:"tray_geo"`
	TrayFetchedAt       string    `json:"tray_fetched_at"`
	TrayExpiresAt       string    `json:"tray_expires_at"`
	TrayPreviousOverlap int       `json:"tray_previous_overlap"`
	UploadStartedAt     string    `json:"upload_started_at"`
	UploadFinishedAt    string    `json:"upload_finished_at"`
	UploadDurationMs    int64     `json:"upload_duration_ms"`
	UploadCompleted     bool      `json:"upload_completed"`
}

func writeRunState(path string, st runState) error {
	buf, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	return nil
}

func readRunState(path string) (runState, error) {
	var st runState
	buf, err := os.ReadFile(path)
	if err != nil {
		return st, fmt.Errorf("read state: %w", err)
	}
	if err := json.Unmarshal(buf, &st); err != nil {
		return st, fmt.Errorf("parse state: %w", err)
	}
	if st.ObjectKey == "" {
		return st, fmt.Errorf("state %s has no object_key", path)
	}
	if st.TrayGeo == nil {
		return st, fmt.Errorf("state %s has no tray_geo", path)
	}
	if len(st.TrayHosts) != trayHostCount {
		return st, fmt.Errorf("state %s has %d tray hosts, want %d", path, len(st.TrayHosts), trayHostCount)
	}
	return st, nil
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

type downloadConfig struct {
	continueOnSlabFailure bool
	maxBufferedChunks     int
	hostTimeout           time.Duration
}

type downloadOutcome struct {
	started       time.Time
	finished      time.Time
	duration      time.Duration
	totalBytes    int64
	aborted       bool
	events        []shardFailureEvent
	counts        failureCounts
	perHost       map[string]*hostFailureCounts
	perSlab       map[int]int
	perSlabFunds  map[int]map[string]struct{}
	failedSlabs   []int
	distinctHosts map[string]struct{}
	shardsOK      int
}

func performDownload(sdk *siastorage.SDK, obj siastorage.Object, cfg downloadConfig) (downloadOutcome, error) {
	started := time.Now().UTC()
	col := newCollector(started)
	opts := []siastorage.DownloadOption{
		siastorage.WithDownloadShardFailures(col.failure),
		siastorage.WithDownloadProgress(col.progress),
	}
	if cfg.maxBufferedChunks > 0 {
		opts = append(opts, siastorage.WithDownloadMaxBufferedChunks(cfg.maxBufferedChunks))
	}
	if cfg.hostTimeout > 0 {
		opts = append(opts, siastorage.WithDownloadHostTimeout(cfg.hostTimeout))
	}
	if cfg.continueOnSlabFailure {
		opts = append(opts, siastorage.WithDownloadSkipFailedSlabs(), siastorage.WithDownloadSlabFailure(col.slabFailure))
	}

	rc, err := sdk.Download(obj, opts...)
	if err != nil {
		return downloadOutcome{}, err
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
	out := downloadOutcome{
		started:       started,
		finished:      finished,
		duration:      duration,
		totalBytes:    total,
		aborted:       aborted,
		events:        col.events,
		counts:        col.counts,
		perHost:       col.perHost,
		perSlab:       col.perSlab,
		perSlabFunds:  col.perSlabFunds,
		failedSlabs:   col.failedSlabs,
		distinctHosts: col.distinctHosts,
		shardsOK:      col.shardsOK,
	}
	col.mu.Unlock()
	return out, nil
}

type reportBase struct {
	profileName      string
	overallStarted   time.Time
	overallFinished  time.Time
	freshObject      bool
	uploadStartedAt  time.Time
	uploadFinishedAt time.Time
	uploadDuration   time.Duration
	uploadedBytes    uint64
	trayHosts        []string
	trayRequested    int
	trayGeo          *geoPoint
	trayFetchedAt    time.Time
	trayExpiresAt    string
	trayOverlapPrev  int
	deletedPrevObjs  []string
	cleanupErrs      []string
	phaseMarkerEpoch int64
}

func buildShardReport(key types.Hash256, obj siastorage.Object, out downloadOutcome, base reportBase) (shardFailuresReport, int) {
	slabsList := obj.Slabs()
	failedSlabs := append([]int(nil), out.failedSlabs...)
	sort.Ints(failedSlabs)
	events := out.events
	counts := out.counts
	perHost := out.perHost
	perSlab := out.perSlab
	perSlabFunds := out.perSlabFunds
	distinctHosts := out.distinctHosts
	shardsOK := out.shardsOK
	aborted := out.aborted
	total := out.totalBytes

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
		DownloadDurationM:       out.duration.Milliseconds(),
		TotalRefusals:           len(events),
		DistinctHostsRefused:    len(distinctHosts),
		PeakRefusalsPerSlab:     peakCount,
		PeakSlabIndex:           peakSlabPtr,
		CycleBuckets:            buckets,
		Events:                  events,
		TotalSlabs:              totalSlabs,
		FailedSlabs:             failedSlabs,
		SchemaVersion:           schemaVersion,
		StartedAt:               base.overallStarted.Format(time.RFC3339),
		FinishedAt:              base.overallFinished.Format(time.RFC3339),
		ObjectKey:               key.String(),
		DownloadCompleted:       !aborted && uint64(total) == obj.Size(),
		Valid:                   valid,
		ExitCode:                exitCode,
		InvalidReasons:          reasons,
		Profile:                 base.profileName,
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
		DownloadStartedAt:       out.started.Format(time.RFC3339),
		DownloadFinishedAt:      out.finished.Format(time.RFC3339),
		FreshObject:             base.freshObject,
		TrayHosts:               base.trayHosts,
		TrayRequested:           base.trayRequested,
		TrayGeo:                 base.trayGeo,
		TrayExpiresAt:           base.trayExpiresAt,
		TrayPreviousOverlap:     base.trayOverlapPrev,
		DeletedPreviousObjects:  base.deletedPrevObjs,
		CleanupErrors:           base.cleanupErrs,
	}
	if base.phaseMarkerEpoch > 0 {
		report.PhaseMarkerEpoch = base.phaseMarkerEpoch
		report.PhaseOffsetS = out.started.Unix() - base.phaseMarkerEpoch
	}
	if base.freshObject {
		report.UploadStartedAt = base.uploadStartedAt.Format(time.RFC3339)
		report.UploadFinishedAt = base.uploadFinishedAt.Format(time.RFC3339)
		report.UploadDurationM = base.uploadDuration.Milliseconds()
		report.UploadCompleted = true
		report.UploadedBytes = base.uploadedBytes
	}
	if !base.trayFetchedAt.IsZero() {
		report.TrayFetchedAt = base.trayFetchedAt.Format(time.RFC3339)
	}
	return report, exitCode
}

func writeReport(path string, report shardFailuresReport) error {
	buf, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	return nil
}

func printSummary(key types.Hash256, report shardFailuresReport, out downloadOutcome, hints bool) {
	fmt.Printf("object %s: %d slabs, %d shards succeeded, %d failures (%d out_of_funds)\n",
		key.String(), report.TotalSlabs, report.ShardsSucceeded, len(report.Events), report.FailureCounts.OutOfFunds)
	fmt.Printf("peak_refusals_per_slab=%d peak_fund_refusals_per_slab=%d failed_slabs=%d valid=%v\n",
		report.PeakRefusalsPerSlab, report.PeakFundRefusalsPerSlab, len(report.FailedSlabs), report.Valid)
	fmt.Printf("full_shard_reads=%d out_of_funds_distinct_hosts=%d out_of_funds_per_full_shard_read=%.6f pass=%v\n",
		report.FullShardReads, report.OutOfFundsDistinctHosts, report.OutOfFundsPerFullShard, report.Pass)
	if out.duration > 0 {
		fmt.Printf("read %.2f GiB in %s (%.2f MiB/s)\n", float64(out.totalBytes)/(1<<30), out.duration.Round(time.Millisecond),
			float64(out.totalBytes)/out.duration.Seconds()/(1<<20))
	}
	if report.FreshObject {
		fmt.Printf("upload %s: %.2f GiB in %d ms; tray_size=%d geo=(%.6f,%.6f) fetched_at=%s\n",
			report.ObjectKey, float64(report.UploadedBytes)/(1<<30), report.UploadDurationM,
			len(report.TrayHosts), report.TrayGeo.Lat, report.TrayGeo.Lon, report.TrayFetchedAt)
	}
	fmt.Printf("host_hints=%v\n", hints)
	if len(report.InvalidReasons) > 0 {
		fmt.Printf("invalid: %s\n", strings.Join(report.InvalidReasons, ", "))
	}
}

type previousProbeReport struct {
	Path        string
	ObjectKey   string   `json:"object_key"`
	FreshObject bool     `json:"fresh_object"`
	TrayHosts   []string `json:"tray_hosts"`
}

// loadPreviousProbeReports reads up to max newer/older probe-*.json reports
// from the report directory, excluding the report this run is about to write.
func loadPreviousProbeReports(currentPath string, max int) []previousProbeReport {
	if currentPath == "" {
		return nil
	}
	dir := filepath.Dir(currentPath)
	base := filepath.Base(currentPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || name == base || !strings.HasPrefix(name, "probe-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		names = append(names, name)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	if len(names) > max {
		names = names[:max]
	}
	var out []previousProbeReport
	for _, name := range names {
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		var pr previousProbeReport
		err = json.NewDecoder(f).Decode(&pr)
		f.Close()
		if err != nil || (pr.ObjectKey == "" && len(pr.TrayHosts) == 0) {
			continue
		}
		pr.Path = path
		out = append(out, pr)
	}
	return out
}

// randomGeoPoint draws a uniformly random point on the Earth's surface.
func randomGeoPoint() (lat, lon float64, err error) {
	var b [16]byte
	if _, err = rand.Read(b[:]); err != nil {
		return 0, 0, err
	}
	u := float64(binary.LittleEndian.Uint64(b[:8])) / float64(1<<64)
	v := float64(binary.LittleEndian.Uint64(b[8:])) / float64(1<<64)
	lat = math.Asin(2*u-1) * 180 / math.Pi
	lon = v*360 - 180
	return lat, lon, nil
}

func withGeoPoint(lat, lon float64) api.URLQueryParameterOption {
	return func(q url.Values) {
		q.Set("lat", strconv.FormatFloat(lat, 'g', -1, 64))
		q.Set("lon", strconv.FormatFloat(lon, 'g', -1, 64))
	}
}

// zeroReader is an infinite stream of zero bytes; XORed with a random AES-CTR
// keystream it becomes a fast fresh pseudo-random byte stream for each upload.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func newFreshReader() (io.Reader, error) {
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	stream := cipher.NewCTR(block, make([]byte, aes.BlockSize))
	return &cipher.StreamReader{S: stream, R: zeroReader{}}, nil
}

type downloadFlagSet struct {
	reportPath            *string
	continueOnSlabFailure *bool
	maxBufferedChunks     *int
	hostTimeout           *time.Duration
	hintsFlag             *string
}

func addDownloadFlags(fs *flag.FlagSet) *downloadFlagSet {
	return &downloadFlagSet{
		reportPath:            fs.String("shard-failures-report", "", "write the shard-failure report here"),
		continueOnSlabFailure: fs.Bool("continue-on-slab-failure", false, "zero-fill a slab that misses min shards and keep going"),
		maxBufferedChunks:     fs.Int("download-max-buffered-chunks", 0, "memory ceiling in chunks (0 = SDK default)"),
		hostTimeout:           fs.Duration("host-timeout", 0, "per-host read timeout (0 = SDK default)"),
		hintsFlag:             fs.String("host-hints", "", "on|off; default: the CLI default, overridden by $"+hosthints.EnvVar),
	}
}

func resolveHints(flagVal string) (bool, error) {
	hints := hosthints.Enabled(false, os.Getenv)
	if flagVal != "" {
		on, ok := hosthints.Parse(flagVal)
		if !ok {
			return false, fmt.Errorf("--host-hints expects on or off")
		}
		hints = on
	}
	return hints, nil
}

func buildSDK(prof profile, appKey types.PrivateKey, hints bool, extra ...siastorage.Option) (*siastorage.SDK, error) {
	builder := siastorage.NewBuilder(prof.Indexer, siastorage.AppMetadata{
		Name:        "shard-refusal-probe",
		Description: "Tessera download check",
		ServiceURL:  prof.Indexer,
	})
	opts := append(hosthints.Options(hints), extra...)
	return builder.SDK(appKey, opts...)
}

// isTransient5xx reports whether err is an HTTP 5xx answer from the doorway
// (appclient.CheckAppAuth formats it as "unexpected status code 502: ...").
func isTransient5xx(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unexpected status code 5")
}

// sdkConnectAttempts bounds buildSDKRetry against a transient 5xx on the
// SDK's connect path (GET /auth/check). 2027-01-02 10:38Z: the probe died on
// connect with "failed to check app auth: unexpected status code 502" right
// after a hostfilter/indexd restart.
const sdkConnectAttempts = 4

func buildSDKRetry(prof profile, appKey types.PrivateKey, hints bool, extra ...siastorage.Option) (*siastorage.SDK, error) {
	var err error
	for attempt := 1; attempt <= sdkConnectAttempts; attempt++ {
		var sdk *siastorage.SDK
		sdk, err = buildSDK(prof, appKey, hints, extra...)
		if err == nil {
			return sdk, nil
		}
		if !isTransient5xx(err) || attempt == sdkConnectAttempts {
			break
		}
		time.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
	return nil, err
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
		fmt.Fprintf(fs.Output(), "usage: shard-refusal-probe [--profile <name>] [--indexer <url>] [--app-key-file <path>] run --slabs 640 [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]\n")
		fmt.Fprintf(fs.Output(), "       shard-refusal-probe [--profile <name>] [--indexer <url>] [--app-key-file <path>] run --upload-only --state <path> --slabs 640 [--shard-failures-report <path>] [--host-hints on|off]\n")
		fmt.Fprintf(fs.Output(), "       shard-refusal-probe [--profile <name>] [--indexer <url>] [--app-key-file <path>] run --download-only --state <path> [--phase-marker-epoch <unix>] [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]\n")
		fmt.Fprintf(fs.Output(), "       shard-refusal-probe [--profile <name>] [--indexer <url>] [--app-key-file <path>] download --object-key <hex> [--continue-on-slab-failure] [--shard-failures-report <path>] [--host-hints on|off]\n")
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(1)
	}
	args := fs.Args()
	if len(args) == 0 || (args[0] != "download" && args[0] != "run") {
		fs.Usage()
		os.Exit(1)
	}

	switch args[0] {
	case "download":
		os.Exit(runDownloadCommand(args[1:], *profileName, *indexer, *appKeyHex, *appKeyFile))
	case "run":
		os.Exit(runFreshCommand(args[1:], *profileName, *indexer, *appKeyHex, *appKeyFile))
	}
}

func runDownloadCommand(args []string, profileName, indexer, appKeyHex, appKeyFile string) int {
	dfs := flag.NewFlagSet("download", flag.ExitOnError)
	objectKey := dfs.String("object-key", "", "hex object key to download")
	df := addDownloadFlags(dfs)
	if err := dfs.Parse(args); err != nil {
		os.Exit(1)
	}
	if *objectKey == "" {
		fmt.Fprintln(os.Stderr, "download: --object-key is required")
		return 1
	}
	prof, err := resolveProfile(profileName, indexer, appKeyHex, appKeyFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	hints, err := resolveHints(*df.hintsFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "download:", err)
		return 1
	}
	appKey, err := parseAppKey(prof.AppKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	var key types.Hash256
	if err := key.UnmarshalText([]byte(*objectKey)); err != nil {
		fmt.Fprintf(os.Stderr, "bad object key: %v\n", err)
		return 1
	}

	ctx := context.Background()
	sdk, err := buildSDKRetry(prof, appKey, hints)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		return 1
	}
	defer sdk.Close()

	obj, err := sdk.Object(ctx, key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "object: %v\n", err)
		return 1
	}
	if len(obj.Slabs()) == 0 {
		fmt.Fprintln(os.Stderr, "object has no slabs")
		return 1
	}
	out, err := performDownload(sdk, obj, downloadConfig{
		continueOnSlabFailure: *df.continueOnSlabFailure,
		maxBufferedChunks:     *df.maxBufferedChunks,
		hostTimeout:           *df.hostTimeout,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "download: %v\n", err)
		return 1
	}
	report, exitCode := buildShardReport(key, obj, out, reportBase{
		profileName:     profileName,
		overallStarted:  out.started,
		overallFinished: out.finished,
	})
	if *df.reportPath != "" {
		if err := writeReport(*df.reportPath, report); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
	}
	printSummary(key, report, out, hints)
	return exitCode
}

func sameHostSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, k := range a {
		set[k] = struct{}{}
	}
	for _, k := range b {
		if _, ok := set[k]; !ok {
			return false
		}
	}
	return true
}

func hostOverlap(a, b []string) int {
	set := make(map[string]struct{}, len(a))
	for _, k := range a {
		set[k] = struct{}{}
	}
	n := 0
	for _, k := range b {
		if _, ok := set[k]; ok {
			n++
		}
	}
	return n
}

func cleanupPreviousObjects(ctx context.Context, sdk *siastorage.SDK, current types.Hash256, prevs []previousProbeReport) ([]string, []string) {
	var deleted, errs []string
	seen := make(map[string]struct{})
	for _, p := range prevs {
		if !p.FreshObject || p.ObjectKey == "" {
			continue
		}
		if strings.EqualFold(p.ObjectKey, current.String()) {
			continue
		}
		if _, dup := seen[strings.ToLower(p.ObjectKey)]; dup {
			continue
		}
		seen[strings.ToLower(p.ObjectKey)] = struct{}{}
		var k types.Hash256
		if err := k.UnmarshalText([]byte(p.ObjectKey)); err != nil {
			errs = append(errs, fmt.Sprintf("%s: bad object key: %v", p.ObjectKey, err))
			continue
		}
		if err := sdk.DeleteObject(ctx, k); err != nil {
			var he *appclient.HTTPError
			if errors.As(err, &he) && he.StatusCode == http.StatusNotFound {
				continue
			}
			if strings.Contains(strings.ToLower(err.Error()), "not found") {
				continue
			}
			errs = append(errs, fmt.Sprintf("%s: %v", k, err))
			continue
		}
		deleted = append(deleted, k.String())
	}
	return deleted, errs
}

// freshTray is a freshly drawn geo point and the exact 40-host tray returned
// for it.
type freshTray struct {
	lat, lon  float64
	keys      []string
	fetchedAt time.Time
	overlap   int
}

func prepareFreshTray(ctx context.Context, ac *appclient.Client, appKey types.PrivateKey, prevTray []string) (freshTray, error) {
	var t freshTray
	const trayAttempts = 4
	var lastTrayErr error
	for attempt := 0; attempt < trayAttempts; attempt++ {
		lat, lon, err := randomGeoPoint()
		if err != nil {
			return t, fmt.Errorf("geo point: %w", err)
		}
		trayInfos, herr := ac.Hosts(ctx, appKey, api.WithLimit(trayHostCount), withGeoPoint(lat, lon))
		if herr != nil {
			// A 5xx from the doorway (Cloudflare 502 on a slow hostfilter
			// response, 503, 504) is transient: redraw the geo point and retry
			// within the attempt budget instead of abandoning the run. On
			// 2027-01-02 08:24Z the scheduled probe died here after one 502
			// and wrote no report.
			var he *appclient.HTTPError
			if errors.As(herr, &he) && he.StatusCode >= 500 && attempt < trayAttempts-1 {
				lastTrayErr = fmt.Errorf("fetch tray (attempt %d): %w", attempt+1, herr)
				select {
				case <-ctx.Done():
					return t, fmt.Errorf("fetch tray: %w", herr)
				case <-time.After(time.Duration(attempt+1) * 2 * time.Second):
				}
				continue
			}
			return t, fmt.Errorf("fetch tray: %w", herr)
		}
		trayAt := time.Now().UTC()
		keys := make([]string, len(trayInfos))
		for i, h := range trayInfos {
			keys[i] = h.PublicKey.String()
		}
		if len(keys) != trayHostCount {
			lastTrayErr = fmt.Errorf("tray has %d hosts, want exactly %d", len(keys), trayHostCount)
			continue
		}
		distinct := make(map[string]struct{}, len(keys))
		for _, k := range keys {
			distinct[k] = struct{}{}
		}
		if len(distinct) != trayHostCount {
			lastTrayErr = fmt.Errorf("tray has %d distinct hosts, want exactly %d", len(distinct), trayHostCount)
			continue
		}
		if len(prevTray) > 0 && sameHostSet(keys, prevTray) {
			lastTrayErr = fmt.Errorf("tray is identical to previous run's tray; redrawing geo point")
			continue
		}
		return freshTray{lat: lat, lon: lon, keys: keys, fetchedAt: trayAt, overlap: hostOverlap(keys, prevTray)}, nil
	}
	return t, fmt.Errorf("fresh tray: %w", lastTrayErr)
}

func previousTrayFromReports(reportPath string) []string {
	for _, p := range loadPreviousProbeReports(reportPath, 5) {
		if len(p.TrayHosts) > 0 {
			return p.TrayHosts
		}
	}
	return nil
}

// uploadFreshObject uploads and pins a fresh random object to the tray, then
// confirms every object host is inside that tray.
func uploadFreshObject(ctx context.Context, sdk *siastorage.SDK, ac *appclient.Client, appKey types.PrivateKey, slabs int, trayKeys []string) (types.Hash256, time.Time, time.Time, uint64, error) {
	var key types.Hash256
	uploadStarted := time.Now().UTC()
	obj := siastorage.NewEmptyObject()
	uploadBytes := uint64(slabs) * uploadSlabBytes
	reader, err := newFreshReader()
	if err != nil {
		return key, uploadStarted, uploadStarted, 0, fmt.Errorf("fresh data: %w", err)
	}
	uploadOpts := []siastorage.UploadOption{
		siastorage.WithRedundancy(uploadDataShards, uploadParityShards),
	}
	if err := sdk.Upload(ctx, &obj, io.LimitReader(reader, int64(uploadBytes)), uploadOpts...); err != nil {
		return key, uploadStarted, uploadStarted, 0, fmt.Errorf("upload: %w", err)
	}
	if got := len(obj.Slabs()); got != slabs {
		return key, uploadStarted, uploadStarted, 0, fmt.Errorf("upload: got %d slabs, want %d", got, slabs)
	}
	key = obj.ID()
	pinCtx, pinCancel := context.WithTimeout(ctx, 20*time.Minute)
	err = sdk.PinObject(pinCtx, obj)
	pinCancel()
	if err != nil {
		return key, uploadStarted, time.Now().UTC(), uploadBytes, fmt.Errorf("pin: %w", err)
	}
	uploadFinished := time.Now().UTC()

	// Confirm the pinned object's hosts are all inside the geo tray.
	objHosts, err := ac.ObjectHosts(ctx, appKey, key)
	if err != nil {
		return key, uploadStarted, uploadFinished, uploadBytes, fmt.Errorf("object hosts: %w", err)
	}
	traySet := make(map[string]struct{}, len(trayKeys))
	for _, k := range trayKeys {
		traySet[k] = struct{}{}
	}
	outside := 0
	for _, h := range objHosts {
		if _, ok := traySet[h.PublicKey.String()]; !ok {
			outside++
		}
	}
	if outside > 0 {
		return key, uploadStarted, uploadFinished, uploadBytes, fmt.Errorf("upload: %d object hosts outside the %d-host tray", outside, len(trayKeys))
	}
	return key, uploadStarted, uploadFinished, uploadBytes, nil
}

func runFreshCommand(args []string, profileName, indexer, appKeyHex, appKeyFile string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	slabs := fs.Int("slabs", 640, "number of 40 MiB slabs to upload and download")
	uploadOnly := fs.Bool("upload-only", false, "draw a fresh tray, upload+pin a fresh object, write --state; do not download")
	downloadOnly := fs.Bool("download-only", false, "download the object recorded in --state from its tray and write the report")
	statePath := fs.String("state", "", "upload state file (required for --upload-only and --download-only)")
	phaseMarkerEpoch := fs.Int64("phase-marker-epoch", 0, "funding_pass_marker.finished_at (unix seconds) the download was phased to; recorded in the report")
	df := addDownloadFlags(fs)
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}
	if *uploadOnly && *downloadOnly {
		fmt.Fprintln(os.Stderr, "run: --upload-only and --download-only are mutually exclusive")
		return 1
	}
	if (*uploadOnly || *downloadOnly) && *statePath == "" {
		fmt.Fprintln(os.Stderr, "run: --upload-only/--download-only require --state <file>")
		return 1
	}
	if *slabs <= 0 {
		fmt.Fprintln(os.Stderr, "run: --slabs must be positive")
		return 1
	}
	prof, err := resolveProfile(profileName, indexer, appKeyHex, appKeyFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	hints, err := resolveHints(*df.hintsFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		return 1
	}
	appKey, err := parseAppKey(prof.AppKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	ctx := context.Background()
	if *downloadOnly {
		return runDownloadOnlyCommand(ctx, *statePath, df, profileName, prof, appKey, hints, *phaseMarkerEpoch)
	}

	ac := appclient.NewClient(prof.Indexer)
	tray, err := prepareFreshTray(ctx, ac, appKey, previousTrayFromReports(*df.reportPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	sdk, err := buildSDKRetry(prof, appKey, hints,
		siastorage.WithHostQueryOptions(api.WithLimit(trayHostCount), withGeoPoint(tray.lat, tray.lon)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		return 1
	}
	defer sdk.Close()

	runStarted := time.Now().UTC()
	key, uploadStarted, uploadFinished, uploadBytes, err := uploadFreshObject(ctx, sdk, ac, appKey, *slabs, tray.keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	trayGeo := &geoPoint{Lat: tray.lat, Lon: tray.lon}

	if *uploadOnly {
		st := runState{
			SchemaVersion:       schemaVersion,
			ObjectKey:           key.String(),
			Slabs:               *slabs,
			UploadedBytes:       uploadBytes,
			Profile:             profileName,
			TrayHosts:           tray.keys,
			TrayRequested:       trayHostCount,
			TrayGeo:             trayGeo,
			TrayFetchedAt:       tray.fetchedAt.Format(time.RFC3339),
			TrayExpiresAt:       "",
			TrayPreviousOverlap: tray.overlap,
			UploadStartedAt:     uploadStarted.Format(time.RFC3339),
			UploadFinishedAt:    uploadFinished.Format(time.RFC3339),
			UploadDurationMs:    uploadFinished.Sub(uploadStarted).Milliseconds(),
			UploadCompleted:     true,
		}
		if err := writeRunState(*statePath, st); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		fmt.Printf("uploaded %s: %.2f GiB in %d ms; tray_size=%d geo=(%.6f,%.6f) fetched_at=%s; state=%s\n",
			key.String(), float64(uploadBytes)/(1<<30), uploadFinished.Sub(uploadStarted).Milliseconds(),
			len(tray.keys), tray.lat, tray.lon, tray.fetchedAt.Format(time.RFC3339), *statePath)
		return 0
	}

	// Combined legacy run: upload then download immediately (no wrapper phasing).
	prevs := loadPreviousProbeReports(*df.reportPath, 5)
	obj2, err := sdk.Object(ctx, key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "object: %v\n", err)
		return 1
	}
	if len(obj2.Slabs()) == 0 {
		fmt.Fprintln(os.Stderr, "object has no slabs")
		return 1
	}
	out, err := performDownload(sdk, obj2, downloadConfig{
		continueOnSlabFailure: *df.continueOnSlabFailure,
		maxBufferedChunks:     *df.maxBufferedChunks,
		hostTimeout:           *df.hostTimeout,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "download: %v\n", err)
		return 1
	}

	deleted, cleanupErrs := cleanupPreviousObjects(ctx, sdk, key, prevs)
	runFinished := time.Now().UTC()

	report, exitCode := buildShardReport(key, obj2, out, reportBase{
		profileName:      profileName,
		overallStarted:   runStarted,
		overallFinished:  runFinished,
		freshObject:      true,
		uploadStartedAt:  uploadStarted,
		uploadFinishedAt: uploadFinished,
		uploadDuration:   uploadFinished.Sub(uploadStarted),
		uploadedBytes:    uploadBytes,
		trayHosts:        tray.keys,
		trayRequested:    trayHostCount,
		trayGeo:          trayGeo,
		trayFetchedAt:    tray.fetchedAt,
		trayExpiresAt:    "",
		trayOverlapPrev:  tray.overlap,
		deletedPrevObjs:  deleted,
		cleanupErrs:      cleanupErrs,
		phaseMarkerEpoch: *phaseMarkerEpoch,
	})
	if *df.reportPath != "" {
		if err := writeReport(*df.reportPath, report); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
	}
	printSummary(key, report, out, hints)
	return exitCode
}

func runDownloadOnlyCommand(ctx context.Context, statePath string, df *downloadFlagSet, profileName string, prof profile, appKey types.PrivateKey, hints bool, phaseMarkerEpoch int64) int {
	st, err := readRunState(statePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: %v\n", err)
		return 1
	}
	var key types.Hash256
	if err := key.UnmarshalText([]byte(st.ObjectKey)); err != nil {
		fmt.Fprintf(os.Stderr, "bad object key in state: %v\n", err)
		return 1
	}
	uploadStarted, err := time.Parse(time.RFC3339, st.UploadStartedAt)
	if err != nil {
		fmt.Fprintf(os.Stderr, "state: bad upload_started_at: %v\n", err)
		return 1
	}
	uploadFinished, err := time.Parse(time.RFC3339, st.UploadFinishedAt)
	if err != nil {
		fmt.Fprintf(os.Stderr, "state: bad upload_finished_at: %v\n", err)
		return 1
	}
	trayAt, err := time.Parse(time.RFC3339, st.TrayFetchedAt)
	if err != nil {
		fmt.Fprintf(os.Stderr, "state: bad tray_fetched_at: %v\n", err)
		return 1
	}
	prevs := loadPreviousProbeReports(*df.reportPath, 5)

	sdk, err := buildSDKRetry(prof, appKey, hints,
		siastorage.WithHostQueryOptions(api.WithLimit(trayHostCount), withGeoPoint(st.TrayGeo.Lat, st.TrayGeo.Lon)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		return 1
	}
	defer sdk.Close()

	obj2, err := sdk.Object(ctx, key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "object: %v\n", err)
		return 1
	}
	if len(obj2.Slabs()) == 0 {
		fmt.Fprintln(os.Stderr, "object has no slabs")
		return 1
	}
	out, err := performDownload(sdk, obj2, downloadConfig{
		continueOnSlabFailure: *df.continueOnSlabFailure,
		maxBufferedChunks:     *df.maxBufferedChunks,
		hostTimeout:           *df.hostTimeout,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "download: %v\n", err)
		return 1
	}

	deleted, cleanupErrs := cleanupPreviousObjects(ctx, sdk, key, prevs)
	runFinished := time.Now().UTC()

	report, exitCode := buildShardReport(key, obj2, out, reportBase{
		profileName:      profileName,
		overallStarted:   uploadStarted,
		overallFinished:  runFinished,
		freshObject:      true,
		uploadStartedAt:  uploadStarted,
		uploadFinishedAt: uploadFinished,
		uploadDuration:   uploadFinished.Sub(uploadStarted),
		uploadedBytes:    st.UploadedBytes,
		trayHosts:        st.TrayHosts,
		trayRequested:    trayHostCount,
		trayGeo:          st.TrayGeo,
		trayFetchedAt:    trayAt,
		trayExpiresAt:    st.TrayExpiresAt,
		trayOverlapPrev:  st.TrayPreviousOverlap,
		deletedPrevObjs:  deleted,
		cleanupErrs:      cleanupErrs,
		phaseMarkerEpoch: phaseMarkerEpoch,
	})
	if *df.reportPath != "" {
		if err := writeReport(*df.reportPath, report); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
	}
	printSummary(key, report, out, hints)
	return exitCode
}
