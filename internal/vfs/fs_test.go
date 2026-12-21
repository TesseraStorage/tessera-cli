package vfs

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testFS(t *testing.T, store Store, opts Options) *FS {
	t.Helper()
	dir := t.TempDir()
	if opts.CacheDir == "" {
		opts.CacheDir = filepath.Join(dir, "cache")
	}
	if opts.StagingDir == "" {
		opts.StagingDir = filepath.Join(dir, "staging")
	}
	if opts.Debounce == 0 {
		opts.Debounce = 20 * time.Millisecond
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = time.Hour
	}
	if opts.Device == "" {
		opts.Device = "testhost"
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC) }
	}
	fs, err := New(store, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	return fs
}

func TestDirectoryOpsAndReservedHidden(t *testing.T) {
	store := NewMemStore()
	store.Put("docs/readme.txt", "hello")
	store.Put(".tessera-trash/abcd1234/old.txt", "gone")
	store.Put(".tessera-versions/docs/readme.txt/stamp", "ver")
	store.Put(".tessera-thumbs/x.jpg", "thumb")
	store.Put(".tessera-folders/v1/empty", "")
	fs := testFS(t, store, Options{})

	ents, err := fs.ReadDir("")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range ents {
		names[e.Name] = true
		if strings.HasPrefix(e.Name, ".tessera-") {
			t.Errorf("reserved name %s leaked into listing", e.Name)
		}
	}
	if !names["docs"] || !names["empty"] {
		t.Fatalf("listing = %v, want docs and empty", names)
	}
	if err := fs.Mkdir("photos/2026"); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Stat("photos/2026"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Content(".tessera-folders/v1/photos/2026"); !ok {
		t.Fatal("mkdir should persist an empty-folder placeholder")
	}
	if err := fs.Remove("docs"); err != ErrNotEmpty {
		t.Fatalf("rmdir non-empty: %v", err)
	}
}

func TestRangedReadsAndCacheEviction(t *testing.T) {
	store := NewMemStore()
	payload := strings.Repeat("abcdefghij", 300) // 3000 bytes
	store.Put("video.bin", payload)
	fs := testFS(t, store, Options{CacheSize: 1500, BlockSize: 500})

	buf := make([]byte, 20)
	n, err := fs.Open("video.bin", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.ReadAt(buf, 1000); err != nil {
		t.Fatal(err)
	}
	if string(buf) != payload[1000:1020] {
		t.Fatalf("range read = %q", buf)
	}
	_ = n.Close()

	// Fill more than the cache budget so LRU must evict.
	for off := int64(0); off < 3000; off += 500 {
		tmp := make([]byte, 10)
		h, err := fs.Open("video.bin", os.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = h.ReadAt(tmp, off)
		_ = h.Close()
	}
	if used := fs.Cache().Used(); used > 1500 {
		t.Fatalf("cache used %d, want <= 1500", used)
	}
}

func TestStagedWritesAndRapidSaveCoalescing(t *testing.T) {
	store := NewMemStore()
	fs := testFS(t, store, Options{Debounce: 80 * time.Millisecond})

	for i := 0; i < 5; i++ {
		h, err := fs.Open("notes.txt", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Write([]byte("save-" + itoa(i))); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if store.UploadCount() != 1 {
		t.Fatalf("uploads = %d, want 1 coalesced save", store.UploadCount())
	}
	got, ok := store.Content("notes.txt")
	if !ok || got != "save-4" {
		t.Fatalf("content = %q ok=%v", got, ok)
	}
}

func TestRenameWithoutReupload(t *testing.T) {
	store := NewMemStore()
	store.Put("a/old.txt", "payload")
	before := store.UploadCount()
	fs := testFS(t, store, Options{})
	if err := fs.Rename("a/old.txt", "b/new.txt"); err != nil {
		t.Fatal(err)
	}
	if store.UploadCount() != before {
		t.Fatalf("rename uploaded data (%d -> %d)", before, store.UploadCount())
	}
	if _, ok := store.Content("a/old.txt"); ok {
		t.Fatal("old path still live")
	}
	got, ok := store.Content("b/new.txt")
	if !ok || got != "payload" {
		t.Fatalf("moved content = %q", got)
	}
}

func TestDeleteMovesToTrash(t *testing.T) {
	store := NewMemStore()
	obj := store.Put("keep/me.txt", "bye")
	fs := testFS(t, store, Options{})
	if err := fs.Remove("keep/me.txt"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Content("keep/me.txt"); ok {
		t.Fatal("file still live after delete")
	}
	want := trashPath(obj.SHA256, "keep/me.txt")
	if _, ok := store.Content(want); !ok {
		t.Fatalf("trash path %s missing; have %v", want, store.Paths())
	}
}

func TestConflictCopyWhenRemoteChanged(t *testing.T) {
	store := NewMemStore()
	store.Put("doc.txt", "v1")
	fs := testFS(t, store, Options{Debounce: time.Hour})
	h, err := fs.Open("doc.txt", os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write([]byte("local-edit")); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	store.Put("doc.txt", "remote-edit")
	if err := fs.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := fs.FlushNow("doc.txt"); err != nil {
		t.Fatal(err)
	}
	got, _ := store.Content("doc.txt")
	if got != "remote-edit" {
		t.Fatalf("remote original overwritten: %q", got)
	}
	conflict := "doc (conflict testhost 2026-12-21).txt"
	got, ok := store.Content(conflict)
	if !ok || got != "local-edit" {
		t.Fatalf("conflict copy %s = %q ok=%v paths=%v", conflict, got, ok, store.Paths())
	}
}

func TestLowBalanceReadOnlyFallbackAndRecovery(t *testing.T) {
	store := NewMemStore()
	store.Put("a.txt", "readable")
	store.Blocked = true
	can := false
	fs := testFS(t, store, Options{
		Debounce:          time.Millisecond,
		IsPaymentRequired: func(err error) bool { return err != nil && strings.Contains(err.Error(), "402") },
		CanUpload: func() error {
			if can {
				return nil
			}
			return ErrLowBalance
		},
		PollInterval: 20 * time.Millisecond,
	})
	if err := fs.WriteFile("b.txt", []byte("nope")); err == nil {
		t.Fatal("write should fail while blocked")
	}
	st := fs.Status()
	if !st.WritesPaused {
		t.Fatal("expected writes paused after 402")
	}
	got, err := fs.ReadFile("a.txt")
	if err != nil || string(got) != "readable" {
		t.Fatalf("reads should still work: %q %v", got, err)
	}
	store.Blocked = false
	can = true
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !fs.Status().WritesPaused {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if fs.Status().WritesPaused {
		t.Fatal("writes should resume after balance recovery")
	}
	if err := fs.WriteFile("b.txt", []byte("yes")); err != nil {
		t.Fatal(err)
	}
}

func TestJunkFilesAreAbsorbed(t *testing.T) {
	store := NewMemStore()
	fs := testFS(t, store, Options{})
	for _, name := range []string{".DS_Store", "._Icon", "Thumbs.db", "desktop.ini"} {
		if err := fs.WriteFile(name, []byte("junk")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, ok := store.Content(name); ok {
			t.Fatalf("%s was uploaded", name)
		}
		got, err := fs.ReadFile(name)
		if err != nil || string(got) != "junk" {
			t.Fatalf("local junk %s = %q %v", name, got, err)
		}
	}
	if store.UploadCount() != 0 {
		t.Fatalf("junk uploads = %d", store.UploadCount())
	}
}

func TestConcurrentAccess(t *testing.T) {
	store := NewMemStore()
	store.Put("shared.txt", strings.Repeat("x", 4096))
	fs := testFS(t, store, Options{CacheSize: 2048, BlockSize: 512})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			buf := make([]byte, 64)
			h, err := fs.Open("shared.txt", os.O_RDONLY, 0)
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			_, _ = h.ReadAt(buf, int64(i*64))
			_ = h.Close()
			_, _ = fs.ReadDir("")
			_, _ = fs.Stat("shared.txt")
		}(i)
	}
	wg.Wait()
}

func TestPrefixScopesListing(t *testing.T) {
	store := NewMemStore()
	store.Put("photos/a.jpg", "img")
	store.Put("docs/a.txt", "doc")
	fs := testFS(t, store, Options{Prefix: "photos"})
	ents, err := fs.ReadDir("")
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 || ents[0].Name != "a.jpg" {
		t.Fatalf("prefix listing = %+v", ents)
	}
}

func TestReadOnlyRejectsWrites(t *testing.T) {
	store := NewMemStore()
	fs := testFS(t, store, Options{ReadOnly: true})
	if err := fs.Mkdir("x"); err != ErrReadOnly {
		t.Fatalf("mkdir: %v", err)
	}
}

func TestTruncateToZeroAndNonZero(t *testing.T) {
	store := NewMemStore()
	store.Put("edit.txt", "hello world")
	fs := testFS(t, store, Options{Debounce: time.Hour})

	if err := fs.Truncate("edit.txt", 0); err != nil {
		t.Fatal(err)
	}
	info, err := fs.Stat("edit.txt")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 0 {
		t.Fatalf("size after truncate 0 = %d", info.Size)
	}

	if err := fs.Truncate("edit.txt", 4); err != nil {
		t.Fatal(err)
	}
	info, err = fs.Stat("edit.txt")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 4 {
		t.Fatalf("size after truncate 4 = %d", info.Size)
	}
	got, err := fs.ReadFile("edit.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("truncated content len = %d, want 4", len(got))
	}
}

func TestHandleSyncKeepsHandleWritable(t *testing.T) {
	store := NewMemStore()
	fs := testFS(t, store, Options{Debounce: time.Hour})
	h, err := fs.Open("redir.txt", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write([]byte("hi\n")); err != nil {
		t.Fatalf("write after sync: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fs.FlushNow("redir.txt"); err != nil {
		t.Fatal(err)
	}
	got, ok := store.Content("redir.txt")
	if !ok || got != "hi\n" {
		t.Fatalf("content = %q ok=%v", got, ok)
	}
}

func stagingFileCount(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if !e.IsDir() {
			n++
		}
	}
	return n
}

func TestCloseDrainsBurstWritesAndClearsStaging(t *testing.T) {
	store := NewMemStore()
	dir := t.TempDir()
	staging := dir + "/staging"
	fs, err := New(store, Options{
		CacheDir:     dir + "/cache",
		StagingDir:   staging,
		Debounce:     time.Hour, // Close must drain; timers will not fire.
		PollInterval: time.Hour,
		Device:       "testhost",
	})
	if err != nil {
		t.Fatal(err)
	}

	const n = 24
	for i := 0; i < n; i++ {
		name := "burst-" + itoa(i) + ".txt"
		h, err := fs.Open(name, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Write([]byte("payload-" + itoa(i))); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if stagingFileCount(t, staging) == 0 {
		t.Fatal("expected staged files before Close")
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	if left := stagingFileCount(t, staging); left != 0 {
		t.Fatalf("staging still has %d files after Close", left)
	}
	for i := 0; i < n; i++ {
		name := "burst-" + itoa(i) + ".txt"
		got, ok := store.Content(name)
		want := "payload-" + itoa(i)
		if !ok || got != want {
			t.Fatalf("%s = %q ok=%v, want %q", name, got, ok, want)
		}
	}
}

// lockyStore fails Upload when another Upload is already in flight, matching
// the fail-fast shared index lock used by production uploads.
type lockyStore struct {
	*MemStore
	inFlight atomicInt
	overlaps atomicInt
}

type atomicInt struct {
	mu sync.Mutex
	n  int
}

func (a *atomicInt) add(d int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n += d
	return a.n
}

func (a *atomicInt) load() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.n
}

func (s *lockyStore) Upload(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (Object, error) {
	if s.inFlight.add(1) > 1 {
		s.overlaps.add(1)
		s.inFlight.add(-1)
		return Object{}, errString("cannot take index lock: already held")
	}
	defer s.inFlight.add(-1)
	time.Sleep(8 * time.Millisecond)
	return s.MemStore.Upload(ctx, p, r, size, mtime)
}

type errString string

func (e errString) Error() string { return string(e) }

func TestBurstWritesSerializeUploadsAgainstIndexLock(t *testing.T) {
	store := &lockyStore{MemStore: NewMemStore()}
	fs := testFS(t, store, Options{Debounce: 15 * time.Millisecond})

	const n = 24
	for i := 0; i < n; i++ {
		name := "lock-" + itoa(i) + ".txt"
		h, err := fs.Open(name, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Write([]byte("v" + itoa(i))); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		missing := 0
		for i := 0; i < n; i++ {
			if _, ok := store.Content("lock-" + itoa(i) + ".txt"); !ok {
				missing++
			}
		}
		if missing == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for i := 0; i < n; i++ {
		name := "lock-" + itoa(i) + ".txt"
		if _, ok := store.Content(name); !ok {
			t.Fatalf("%s never uploaded (overlaps=%d)", name, store.overlaps.load())
		}
	}
	if store.overlaps.load() != 0 {
		t.Fatalf("uploads overlapped %d times; pending flushes must be serialized", store.overlaps.load())
	}
}

type flakyStore struct {
	*MemStore
	mu    sync.Mutex
	fails int
}

func (s *flakyStore) Upload(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (Object, error) {
	s.mu.Lock()
	if s.fails > 0 {
		s.fails--
		s.mu.Unlock()
		return Object{}, errString("temporary upload failure")
	}
	s.mu.Unlock()
	return s.MemStore.Upload(ctx, p, r, size, mtime)
}

func TestFlushRetriesTransientUploadFailure(t *testing.T) {
	store := &flakyStore{MemStore: NewMemStore(), fails: 2}
	fs := testFS(t, store, Options{Debounce: 10 * time.Millisecond})
	h, err := fs.Open("retry.txt", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write([]byte("eventually")); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, ok := store.Content("retry.txt"); ok && got == "eventually" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("transient upload failure was not retried")
}
