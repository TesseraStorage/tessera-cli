//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func testFUSEFS(t *testing.T) (*vfs.FS, *vfs.MemStore, string) {
	t.Helper()
	store := vfs.NewMemStore()
	dir := t.TempDir()
	fs, err := vfs.New(store, vfs.Options{
		CacheDir:     filepath.Join(dir, "cache"),
		StagingDir:   filepath.Join(dir, "staging"),
		Debounce:     time.Hour,
		PollInterval: time.Hour,
		Device:       "testhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	return fs, store, dir
}

func TestFUSEFlushKeepsHandleWritable(t *testing.T) {
	fs, store, _ := testFUSEFS(t)
	h, err := fs.Open("redir.txt", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatal(err)
	}
	f := &fuseFile{h: h}
	if errno := f.Flush(context.Background()); errno != 0 {
		t.Fatalf("Flush errno %v", errno)
	}
	if _, errno := f.Write(context.Background(), []byte("hi\n"), 0); errno != 0 {
		t.Fatalf("Write after Flush errno %v (handle was closed too early)", errno)
	}
	if errno := f.Release(context.Background()); errno != 0 {
		t.Fatalf("Release errno %v", errno)
	}
	if err := fs.FlushNow("redir.txt"); err != nil {
		t.Fatal(err)
	}
	got, ok := store.Content("redir.txt")
	if !ok || got != "hi\n" {
		t.Fatalf("content = %q ok=%v", got, ok)
	}
}

func TestFUSESetattrTruncateAndAttrs(t *testing.T) {
	fs, store, _ := testFUSEFS(t)
	store.Put("exist.txt", "hello world")
	if err := fs.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	node := &fuseNode{vfs: fs, path: "exist.txt"}
	var attr fuse.AttrOut
	if errno := node.Getattr(context.Background(), nil, &attr); errno != 0 {
		t.Fatalf("Getattr errno %v", errno)
	}
	if attr.Nlink < 1 {
		t.Fatalf("Nlink = %d, want >= 1", attr.Nlink)
	}
	if attr.Uid != uint32(os.Getuid()) {
		t.Fatalf("Uid = %d, want %d", attr.Uid, os.Getuid())
	}
	if attr.Atime == 0 {
		t.Fatal("Atime is 0 (epoch); want a real timestamp")
	}

	in := &fuse.SetAttrIn{}
	in.Valid = fuse.FATTR_SIZE
	in.Size = 0
	if errno := node.Setattr(context.Background(), nil, in, &attr); errno != 0 {
		t.Fatalf("Setattr truncate 0 errno %v", errno)
	}
	if attr.Size != 0 {
		t.Fatalf("size after truncate 0 = %d", attr.Size)
	}

	in.Size = 4
	if errno := node.Setattr(context.Background(), nil, in, &attr); errno != 0 {
		t.Fatalf("Setattr truncate 4 errno %v", errno)
	}
	if attr.Size != 4 {
		t.Fatalf("size after truncate 4 = %d", attr.Size)
	}

	root := &fuseNode{vfs: fs, path: ""}
	var dirAttr fuse.AttrOut
	if errno := root.Getattr(context.Background(), nil, &dirAttr); errno != 0 {
		t.Fatalf("root Getattr errno %v", errno)
	}
	if dirAttr.Nlink < 2 {
		t.Fatalf("dir Nlink = %d, want >= 2", dirAttr.Nlink)
	}
}

func TestFUSEMountDupCloseWriteAndOverwrite(t *testing.T) {
	if !fuseAvailable() {
		t.Skip("this runner has no /dev/fuse")
	}
	store := vfs.NewMemStore()
	store.Put("exist.txt", "old-content")
	dir := t.TempDir()
	fs, err := vfs.New(store, vfs.Options{
		CacheDir:     filepath.Join(dir, "cache"),
		StagingDir:   filepath.Join(dir, "staging"),
		Debounce:     20 * time.Millisecond,
		PollInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	mnt := filepath.Join(dir, "mnt")
	if err := os.MkdirAll(mnt, 0755); err != nil {
		t.Fatal(err)
	}
	fm, err := startFUSE(fs, mnt, false, false)
	if err != nil {
		t.Skipf("FUSE mount not permitted: %v", err)
	}
	defer fm.Close()

	path := filepath.Join(mnt, "redir.txt")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Write(dup, []byte("hi\n")); err != nil {
		_ = syscall.Close(dup)
		t.Fatalf("write after close(orig) via dup: %v", err)
	}
	if err := syscall.Close(dup); err != nil {
		t.Fatal(err)
	}

	exist := filepath.Join(mnt, "exist.txt")
	if err := os.WriteFile(exist, []byte("new"), 0644); err != nil {
		t.Fatalf("overwrite with O_TRUNC: %v", err)
	}
	if err := os.Truncate(exist, 0); err != nil {
		t.Fatalf("truncate to 0: %v", err)
	}
	if err := os.Truncate(exist, 2); err != nil {
		t.Fatalf("truncate to 2: %v", err)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing Stat_t")
	}
	if sys.Nlink < 1 {
		t.Fatalf("Nlink = %d", sys.Nlink)
	}
	if sys.Atim.Sec == 0 && sys.Mtim.Sec == 0 {
		t.Fatal("timestamps are epoch")
	}

	if err := fs.FlushNow("redir.txt"); err != nil {
		t.Fatal(err)
	}
	got, ok := store.Content("redir.txt")
	if !ok || got != "hi\n" {
		t.Fatalf("redir content = %q ok=%v", got, ok)
	}
}
