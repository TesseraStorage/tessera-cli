package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestConflictNameSanitizesDevice(t *testing.T) {
	at := time.Date(2026, 12, 21, 15, 4, 5, 0, time.UTC)
	got := conflictName("notes/report.pdf", `Win:PC*?`, at)
	want := "notes/report (conflict Win-PC 2026-12-21).pdf"
	if got != want {
		t.Errorf("conflictName = %q, want %q", got, want)
	}
}

func TestReservedAndUnsafePaths(t *testing.T) {
	if !isReservedSyncPath(".tessera-thumbs/a.jpg") {
		t.Error("thumbs namespace should be reserved")
	}
	if !isReservedSyncPath("docs/.tessera-tmp-1") {
		t.Error(".tessera-tmp-* should be reserved")
	}
	if isReservedSyncPath("docs/report.pdf") {
		t.Error("user files must not be reserved")
	}
	if unsafePathReason("CON.txt") == "" {
		t.Error("Windows reserved names should be rejected")
	}
	if unsafePathReason("ok/file.txt") != "" {
		t.Error("ordinary paths should be allowed")
	}
}

func TestUploadBackoffCapsAtFifteenMinutes(t *testing.T) {
	if got := uploadBackoff(30*time.Second, 0); got != 30*time.Second {
		t.Errorf("no failures: %s", got)
	}
	if got := uploadBackoff(30*time.Second, 20); got != 15*time.Minute {
		t.Errorf("cap: %s", got)
	}
}

func TestSyncHelpExitsZero(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tessera")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-mod=vendor", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"sync", "--help"}, {"folder", "--help"}, {"service", "--help"}} {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "TESSERA_HOME="+filepath.Join(dir, "home"), "HOME="+dir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
		text := strings.ToLower(string(out))
		if strings.Contains(text, "not available yet") {
			t.Errorf("%v still says not available:\n%s", args, out)
		}
		if strings.Contains(text, "tessera-desktop") {
			t.Errorf("%v mentions tessera-desktop:\n%s", args, out)
		}
	}
}
