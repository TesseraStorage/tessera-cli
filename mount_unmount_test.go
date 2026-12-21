package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestUnmountReportsLeftoverStagingAndDoesNotSucceedSilently(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TESSERA_HOME", home)

	mnt := filepath.Join(home, "mnt")
	if err := os.MkdirAll(mnt, 0755); err != nil {
		t.Fatal(err)
	}
	id := mountID(mnt)
	staging := filepath.Join(home, "mounts", id, "staging")
	cache := filepath.Join(home, "mounts", id, "cache")
	if err := os.MkdirAll(staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "leftover.bin"), []byte("unsynced"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveMountRecord(MountRecord{
		ID:         id,
		Mountpoint: mnt,
		Protocol:   "fuse",
		PID:        0,
		CacheDir:   cache,
		StagingDir: staging,
		StartedAt:  time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	err := unmountPath(mnt, unmountOpts{})
	if err == nil {
		t.Fatal("unmount must not succeed silently while staged files remain unsynced")
	}
	if !strings.Contains(err.Error(), "unsynced") && !strings.Contains(err.Error(), "staging") {
		t.Fatalf("error should mention leftover staged files, got: %v", err)
	}
	if !strings.Contains(err.Error(), "1") {
		t.Fatalf("error should report how many files remain, got: %v", err)
	}
}

func TestUnmountForceTimesOutWithUnsyncedWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal-based daemon wait is covered on Unix")
	}
	home := t.TempDir()
	t.Setenv("TESSERA_HOME", home)
	t.Setenv("TESSERA_MOUNT_DRAIN_TIMEOUT", "300ms")

	mnt := filepath.Join(home, "mnt")
	if err := os.MkdirAll(mnt, 0755); err != nil {
		t.Fatal(err)
	}
	id := mountID(mnt)
	staging := filepath.Join(home, "mounts", id, "staging")
	cache := filepath.Join(home, "mounts", id, "cache")
	if err := os.MkdirAll(staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "stuck.bin"), []byte("unsynced"), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	if err := saveMountRecord(MountRecord{
		ID:         id,
		Mountpoint: mnt,
		Protocol:   "nfs",
		PID:        cmd.Process.Pid,
		CacheDir:   cache,
		StagingDir: staging,
		StartedAt:  time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	err := unmountPath(mnt, unmountOpts{force: true})
	if err == nil {
		t.Fatal("forced unmount must not exit successfully while staged files remain")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unsynced") && !strings.Contains(err.Error(), "staging") {
		t.Fatalf("forced unmount should warn about unsynced files, got: %v", err)
	}
}

func TestUnmountSucceedsWhenDaemonAlreadyDetached(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TESSERA_HOME", home)

	mnt := filepath.Join(home, "mnt")
	if err := os.MkdirAll(mnt, 0755); err != nil {
		t.Fatal(err)
	}
	id := mountID(mnt)
	staging := filepath.Join(home, "mounts", id, "staging")
	cache := filepath.Join(home, "mounts", id, "cache")
	if err := os.MkdirAll(staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}

	pid := 0
	if runtime.GOOS != "windows" {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid = cmd.Process.Pid
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}

	if err := saveMountRecord(MountRecord{
		ID:         id,
		Mountpoint: absOr(mnt),
		Protocol:   "fuse",
		PID:        pid,
		CacheDir:   cache,
		StagingDir: staging,
		StartedAt:  time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	if err := unmountPath(mnt, unmountOpts{}); err != nil {
		t.Fatalf("clean daemon exit that already detached the mount must succeed, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "mounts", id+".json")); !os.IsNotExist(err) {
		t.Fatalf("mount record should be removed after a successful unmount, stat err=%v", err)
	}
}

func TestUnmountFailsWhenStillMountedAndDetachFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TESSERA_HOME", home)

	mnt := filepath.Join(home, "mnt")
	if err := os.MkdirAll(mnt, 0755); err != nil {
		t.Fatal(err)
	}
	id := mountID(mnt)
	staging := filepath.Join(home, "mounts", id, "staging")
	cache := filepath.Join(home, "mounts", id, "cache")
	if err := os.MkdirAll(staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveMountRecord(MountRecord{
		ID:         id,
		Mountpoint: absOr(mnt),
		Protocol:   "fuse",
		PID:        0,
		CacheDir:   cache,
		StagingDir: staging,
		StartedAt:  time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	origPresent, origUnmount := mountPresent, unmountOS
	t.Cleanup(func() {
		mountPresent = origPresent
		unmountOS = origUnmount
	})
	mountPresent = func(string) (bool, error) { return true, nil }
	unmountOS = func(protocol, mountpoint string) error {
		return fmt.Errorf("fusermount3 -u %s: device or resource busy", mountpoint)
	}

	err := unmountPath(mnt, unmountOpts{})
	if err == nil {
		t.Fatal("unmount must fail when the mount is still present and detach fails")
	}
	if !strings.Contains(err.Error(), "busy") && !strings.Contains(err.Error(), "fusermount3") {
		t.Fatalf("error should report the detach failure, got: %v", err)
	}
}

func TestUnmountUntrackedNeverMountedPathErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TESSERA_HOME", home)

	mnt := filepath.Join(home, "never-mounted")
	if err := os.MkdirAll(mnt, 0755); err != nil {
		t.Fatal(err)
	}

	err := unmountPath(mnt, unmountOpts{})
	if err == nil {
		t.Fatal("unmount of an untracked, never-mounted path must return an error")
	}
	if !strings.Contains(err.Error(), "no active Tessera mount") {
		t.Fatalf("error should say there is no active Tessera mount, got: %v", err)
	}
}
