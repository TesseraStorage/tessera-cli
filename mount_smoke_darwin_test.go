//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
)

func TestNFSMountSmokeDarwin(t *testing.T) {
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
		t.Skipf("macOS NFS mount not permitted: %v", err)
	}
	defer osUnmount("nfs", mnt)
	data, err := os.ReadFile(filepath.Join(mnt, "smoke.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "nfs-ok" {
		t.Fatalf("read %q", data)
	}
}
