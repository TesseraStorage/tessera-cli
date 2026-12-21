package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

type scenarioFile struct {
	Content string `json:"content"`
	MTime   string `json:"mtime,omitempty"`
	Machine string `json:"machine,omitempty"`
}

type scenarioState struct {
	Content string `json:"content,omitempty"`
	Base    string `json:"base,omitempty"`
	Remote  string `json:"remote,omitempty"`
}

type scenarioExpect struct {
	Local          map[string]string `json:"local,omitempty"`
	Remote         map[string]string `json:"remote,omitempty"`
	LocalContains  []string          `json:"local_contains,omitempty"`
	RemoteContains []string          `json:"remote_contains,omitempty"`
	LocalAbsent    []string          `json:"local_absent,omitempty"`
	RemoteAbsent   []string          `json:"remote_absent,omitempty"`
	TrashRemote    bool              `json:"trash_remote,omitempty"`
	UploadsPaused  bool              `json:"uploads_paused,omitempty"`
	OpsContain     []string          `json:"ops_contain,omitempty"`
	OpsAbsent      []string          `json:"ops_absent,omitempty"`
}

type syncScenario struct {
	Name           string                   `json:"name"`
	Mode           string                   `json:"mode,omitempty"`
	Policy         string                   `json:"policy,omitempty"`
	DeleteRemote   bool                     `json:"delete_remote,omitempty"`
	Machine        string                   `json:"machine,omitempty"`
	Now            string                   `json:"now,omitempty"`
	IgnoreFile     string                   `json:"ignore_file,omitempty"`
	BalanceBlocked bool                     `json:"balance_blocked,omitempty"`
	Local          map[string]scenarioFile  `json:"local,omitempty"`
	Remote         map[string]scenarioFile  `json:"remote,omitempty"`
	Synced         map[string]scenarioState `json:"synced,omitempty"`
	DeletedLocal   []string                 `json:"deleted_local,omitempty"`
	DeletedRemote  []string                 `json:"deleted_remote,omitempty"`
	Expect         scenarioExpect           `json:"expect"`
}

func TestSyncScenarios(t *testing.T) {
	dir := filepath.Join("testdata", "sync-scenarios")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read fixtures: %v", err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatal("no scenario fixtures found")
	}
	for _, name := range names {
		name := name
		t.Run(strings.TrimSuffix(name, ".json"), func(t *testing.T) {
			runSyncScenario(t, filepath.Join(dir, name))
		})
	}
}

func runSyncScenario(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var sc syncScenario
	if err := json.Unmarshal(raw, &sc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TESSERA_HOME", filepath.Join(home, ".tessera"))

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if sc.Now != "" {
		parsed, err := time.Parse(time.RFC3339, sc.Now)
		if err != nil {
			t.Fatalf("now: %v", err)
		}
		now = parsed
	}
	prevClock := syncNow
	syncNow = func() time.Time { return now }
	t.Cleanup(func() { syncNow = prevClock })

	root := t.TempDir()
	if sc.IgnoreFile != "" {
		if err := os.WriteFile(filepath.Join(root, ".tesseraignore"), []byte(sc.IgnoreFile), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, f := range sc.Local {
		writeScenarioFile(t, root, rel, f, now)
	}

	store := newMemSyncStore()
	store.blocked = sc.BalanceBlocked
	prefix := "tessera/scenario"
	for rel, f := range sc.Remote {
		mtime := now
		if f.MTime != "" {
			if parsed, err := time.Parse(time.RFC3339, f.MTime); err == nil {
				mtime = parsed
			}
		}
		machine := f.Machine
		if machine == "" {
			machine = "peer"
		}
		store.put(prefix+"/"+rel, f.Content, machine, mtime)
	}

	policy := sc.Policy
	if policy == "" {
		policy = defaultConflictPolicy
	}
	mode := sc.Mode
	if mode == "" {
		mode = modeTwoWay
	}
	cfg := &SyncConfig{
		ID:             "scenario",
		LocalPath:      root,
		RemotePrefix:   prefix,
		ConflictPolicy: policy,
		Mode:           mode,
		DeleteRemote:   sc.DeleteRemote,
	}
	st := newSyncState(cfg.ID)
	ig, err := newIgnore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	machine := sc.Machine
	if machine == "" {
		machine = "testhost"
	}
	eng := &SyncEngine{
		cfg:     cfg,
		state:   st,
		rt:      store,
		ig:      ig,
		opts:    SyncOptions{ConflictMode: policy, Mode: mode, DeleteRemote: sc.DeleteRemote},
		machine: machine,
	}
	if sc.BalanceBlocked {
		eng.opts.BalanceCheck = func() error {
			return &paymentRequiredError{Reason: "insufficient_balance"}
		}
	}

	// Seed the last-synced ledger from the fixture.
	liveSeed, _ := store.LivePaths(context.Background())
	for rel, s := range sc.Synced {
		hash := s.Base
		var size int64
		var mtime time.Time
		if s.Content != "" && hash == "" {
			hash = hashForUploadBytes([]byte(s.Content))
			size = int64(len(s.Content))
			mtime = now
		} else if f, ok := sc.Local[rel]; ok {
			if hash == "" {
				hash = hashForUploadBytes([]byte(f.Content))
			}
			size = int64(len(f.Content))
			mtime = now
		} else if f, ok := sc.Remote[rel]; ok {
			if hash == "" {
				hash = hashForUploadBytes([]byte(f.Content))
			}
			size = int64(len(f.Content))
			mtime = now
		}
		ent := &EntryState{BaseSHA256: hash, ObjectID: "base-" + rel, Size: size, ModTime: mtime}
		if pi, ok := liveSeed[prefix+"/"+rel]; ok {
			st.applyRemoteEvent(rel, pi)
		} else if s.Remote != "" {
			st.Remote[rel] = &RemoteEntry{ObjectID: "remote-" + rel, SHA256: s.Remote, Size: size, ModTime: mtime}
		} else if s.Content != "" {
			// Last agreement matches the synced content; the live object id
			// may have changed if the fixture also lists a remote edit.
			st.Remote[rel] = &RemoteEntry{ObjectID: ent.ObjectID, SHA256: hash, Size: size, ModTime: mtime}
		}
		st.Entries[rel] = ent
	}
	for _, rel := range sc.DeletedLocal {
		if ent := st.Entries[rel]; ent != nil {
			ent.DeletedLocal = true
		} else {
			st.Entries[rel] = &EntryState{DeletedLocal: true, BaseSHA256: "gone"}
		}
	}
	for _, rel := range sc.DeletedRemote {
		st.Remote[rel] = &RemoteEntry{Deleted: true, Updated: now}
	}
	// Paths that exist remotely but were not listed in synced still need a
	// remote view so the planner can see them.
	live, _ := store.LivePaths(context.Background())
	for remotePath, info := range live {
		rel, ours := eng.localPathForRemote(remotePath)
		if !ours {
			continue
		}
		if _, ok := st.Remote[rel]; !ok {
			st.applyRemoteEvent(rel, info)
		}
	}

	if err := eng.ScanLocal(); err != nil {
		t.Fatal(err)
	}
	if n := eng.markMissingLocal(); n > 0 {
		t.Logf("marked %d missing local path(s)", n)
	}
	ops := eng.Plan()
	gotOps := describeOps(ops)
	for _, want := range sc.Expect.OpsContain {
		if !strings.Contains(gotOps, want) {
			t.Errorf("plan %q does not contain %q", gotOps, want)
		}
	}
	for _, bad := range sc.Expect.OpsAbsent {
		if strings.Contains(gotOps, bad) {
			t.Errorf("plan %q unexpectedly contains %q", gotOps, bad)
		}
	}

	res, err := eng.Apply(context.Background(), ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) > 0 && !sc.BalanceBlocked {
		t.Errorf("apply errors: %v", res.Errors)
	}
	if sc.Expect.UploadsPaused && !res.UploadsPaused {
		t.Errorf("want uploads paused, result=%+v errors=%v", res, res.Errors)
	}
	if !sc.Expect.UploadsPaused && res.UploadsPaused {
		t.Errorf("uploads paused unexpectedly: %s", res.PauseReason)
	}

	for rel, want := range sc.Expect.Local {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Errorf("local %s: %v", rel, err)
			continue
		}
		if string(got) != want {
			t.Errorf("local %s = %q, want %q", rel, got, want)
		}
	}
	for _, rel := range sc.Expect.LocalAbsent {
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err == nil {
			t.Errorf("local %s should be absent", rel)
		}
	}
	for _, needle := range sc.Expect.LocalContains {
		if !localTreeContains(t, root, needle) {
			t.Errorf("local tree does not contain a path matching %q", needle)
		}
	}
	for rel, want := range sc.Expect.Remote {
		got, ok := store.contentAt(prefix + "/" + rel)
		if !ok {
			t.Errorf("remote %s missing", rel)
			continue
		}
		if got != want {
			t.Errorf("remote %s = %q, want %q", rel, got, want)
		}
	}
	for _, rel := range sc.Expect.RemoteAbsent {
		if _, ok := store.contentAt(prefix + "/" + rel); ok {
			t.Errorf("remote %s should be absent", rel)
		}
	}
	for _, needle := range sc.Expect.RemoteContains {
		if !remoteStoreContains(store, needle) {
			t.Errorf("remote store does not contain a path matching %q", needle)
		}
	}
	if sc.Expect.TrashRemote {
		found := false
		live, _ := store.LivePaths(context.Background())
		for p := range live {
			if strings.Contains(p, TrashPrefix+"/") {
				found = true
				break
			}
		}
		if !found {
			t.Error("want the deleted remote object in .tessera-trash")
		}
	}
}

func writeScenarioFile(t *testing.T, root, rel string, f scenarioFile, fallback time.Time) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(f.Content), 0644); err != nil {
		t.Fatal(err)
	}
	mtime := fallback
	if f.MTime != "" {
		if parsed, err := time.Parse(time.RFC3339, f.MTime); err == nil {
			mtime = parsed
		}
	}
	_ = os.Chtimes(abs, mtime, mtime)
}

func hashForUploadBytes(b []byte) string {
	if len(b) == 0 {
		return emptyFileSentinelHash
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func localTreeContains(t *testing.T, root, needle string) bool {
	t.Helper()
	found := false
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if strings.Contains(filepath.ToSlash(rel), needle) {
			found = true
		}
		return nil
	})
	return found
}

func remoteStoreContains(store *memSyncStore, needle string) bool {
	live, _ := store.LivePaths(context.Background())
	for p := range live {
		if strings.Contains(p, needle) {
			return true
		}
	}
	return false
}
