//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
)

func TestUnescapeMountField(t *testing.T) {
	got := unescapeMountField(`/tmp/tessera\040mount`)
	if got != "/tmp/tessera mount" {
		t.Fatalf("unescape = %q", got)
	}
	if unescapeMountField("/mnt/tessera") != "/mnt/tessera" {
		t.Fatal("plain paths should be unchanged")
	}
}

func TestPathIsMountedSeesLiveFUSEMount(t *testing.T) {
	if !fuseAvailable() {
		t.Skip("this runner has no /dev/fuse")
	}
	store := vfs.NewMemStore()
	store.Put("hello.txt", "hello")
	dir := t.TempDir()
	fs, err := vfs.New(store, vfs.Options{
		CacheDir:     filepath.Join(dir, "cache"),
		StagingDir:   filepath.Join(dir, "staging"),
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

	mounted, err := pathIsMounted(mnt)
	if err != nil {
		t.Fatal(err)
	}
	if !mounted {
		t.Fatal("live FUSE mountpoint should be reported as mounted")
	}

	link := filepath.Join(dir, "mnt-link")
	if err := os.Symlink(mnt, link); err != nil {
		t.Fatal(err)
	}
	mounted, err = pathIsMounted(link)
	if err != nil {
		t.Fatal(err)
	}
	if !mounted {
		t.Fatal("symlink to a live FUSE mountpoint should be reported as mounted")
	}

	if err := fm.Close(); err != nil {
		t.Fatal(err)
	}
	mounted, err = pathIsMounted(mnt)
	if err != nil {
		t.Fatal(err)
	}
	if mounted {
		t.Fatal("FUSE mountpoint should disappear from the mount table after detach")
	}
}
