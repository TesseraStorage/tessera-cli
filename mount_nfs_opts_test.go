package main

import (
	"strings"
	"testing"
)

func TestNFSMountOptionsLinuxVsDarwin(t *testing.T) {
	linux := nfsMountOptions("linux", "2049")
	if !strings.Contains(linux, "nolock") {
		t.Fatalf("linux options missing nolock: %s", linux)
	}
	if strings.Contains(linux, "nolocks") {
		t.Fatalf("linux options must use nolock, got %s", linux)
	}
	if !strings.Contains(linux, "addr=127.0.0.1") {
		t.Fatalf("linux options missing addr=127.0.0.1: %s", linux)
	}
	if !strings.Contains(linux, "port=2049") || !strings.Contains(linux, "mountport=2049") {
		t.Fatalf("linux options missing ports: %s", linux)
	}

	darwin := nfsMountOptions("darwin", "2049")
	if !strings.Contains(darwin, "nolocks") {
		t.Fatalf("darwin options missing nolocks: %s", darwin)
	}
	if strings.Contains(darwin, "nolock,") || strings.HasSuffix(darwin, "nolock") {
		t.Fatalf("darwin options should keep nolocks, got %s", darwin)
	}
}

func TestNFSMountPrivilegeHint(t *testing.T) {
	hint := nfsMountPrivilegeHint("mount.nfs: Operation not permitted")
	if hint == "" {
		t.Fatal("expected a privilege hint")
	}
	if !strings.Contains(hint, "--protocol fuse") || !strings.Contains(hint, "sudo") {
		t.Fatalf("hint = %q", hint)
	}
	if nfsMountPrivilegeHint("connection refused") != "" {
		t.Fatal("unrelated errors should not get the privilege hint")
	}
}
