//go:build windows

package main

import (
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
)

func TestWebDAVMountSmokeWindows(t *testing.T) {
	store := vfs.NewMemStore()
	store.Put("smoke.txt", "dav-ok")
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
	srv, err := startWebDAV(fs, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	resp, err := http.Get("http://" + srv.addr + "/smoke.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "dav-ok" {
		t.Fatalf("GET %q", body)
	}

	// Drive mapping needs WebClient. Skip cleanly when the runner cannot map.
	if err := windowsWebDAVPreflight(); err != nil {
		t.Skipf("WebClient not ready: %v", err)
	}
}
