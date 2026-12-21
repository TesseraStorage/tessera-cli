package vfs

import (
	"context"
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
