//go:build unix

package main

import "testing"

func TestUnmountFUSEAlreadyDetachedSucceeds(t *testing.T) {
	dir := t.TempDir()
	if err := unmountFUSE(dir); err != nil {
		t.Fatalf("unmountFUSE on an already detached path must succeed, got: %v", err)
	}
	if err := osUnmount("fuse", dir); err != nil {
		t.Fatalf("osUnmount(fuse) on an already detached path must succeed, got: %v", err)
	}
}
