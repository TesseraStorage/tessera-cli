//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
)

func TestFUSEMountSmoke(t *testing.T) {
	if !fuseAvailable() {
		t.Skip("this runner has no /dev/fuse")
	}
	store := vfs.NewMemStore()
	store.Put("smoke.txt", "fuse-ok")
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

	data, err := os.ReadFile(filepath.Join(mnt, "smoke.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "fuse-ok" {
		t.Fatalf("read %q", data)
	}
	if err := os.WriteFile(filepath.Join(mnt, "new.txt"), []byte("written"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := fs.FlushNow("new.txt"); err != nil {
		t.Fatal(err)
	}
	if err := fm.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNFSMountSmokeLinux(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("kernel NFS mounts need root on this runner")
	}
	store := vfs.NewMemStore()
	store.Put("smoke.txt", "nfs-ok")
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
	srv, err := startNFS(fs)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	mnt := filepath.Join(dir, "mnt")
	_ = os.MkdirAll(mnt, 0755)
	if err := mountNFS(srv.addr, mnt); err != nil {
		t.Skipf("NFS mount not available: %v", err)
	}
	defer unmountGeneric(mnt)
	data, err := os.ReadFile(filepath.Join(mnt, "smoke.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "nfs-ok" {
		t.Fatalf("read %q", data)
	}
}
