package main

import (
	"os"
	"runtime"
	"testing"
)

// assertPrivateMode checks Unix 0600 permissions. Windows does not store
// those bits, so the check is skipped there.
func assertPrivateMode(t *testing.T, fi os.FileInfo, label string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("%s mode = %o, want 0600", label, fi.Mode().Perm())
	}
}
