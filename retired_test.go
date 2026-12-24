package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Share links are available again: the top-level usage text and the
// per-command help name share and fetch, and neither sits in the
// not-available-yet set.
func TestShareAndFetchAreAvailable(t *testing.T) {
	low := strings.ToLower(usageText)
	for _, want := range []string{"{exe} share", "{exe} fetch"} {
		if !strings.Contains(low, want) {
			t.Errorf("usage text missing %q", want)
		}
	}
	for _, want := range []string{"{exe} sync", "{exe} folder", "{exe} service"} {
		if !strings.Contains(usageText, want) {
			t.Errorf("usage text missing %q", want)
		}
	}
	for _, c := range []string{"share", "fetch"} {
		if notAvailableYetCommands[c] {
			t.Errorf("%s is still listed as not available yet", c)
		}
		if strings.TrimSpace(commandHelp[c]) == "" {
			t.Errorf("no --help text for %s", c)
		}
	}
	if !strings.Contains(commandHelp["share"], "--ttl") || !strings.Contains(commandHelp["share"], "--single-use") || !strings.Contains(commandHelp["share"], "--revoke") {
		t.Error("share help must document --ttl, --single-use and --revoke")
	}
	// The message helper still names the command when one is disabled.
	m := notAvailableYetMessage("sync")
	if !strings.Contains(m, "not available yet") || !strings.Contains(m, " sync'") {
		t.Errorf("message: %q", m)
	}
}

// End to end through the built binary: share/fetch reach their own help and
// argument checks (no longer the retired-command message), without needing a
// login for help or usage errors.
func TestShareAndFetchEndToEnd(t *testing.T) {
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
	env := append(os.Environ(), "TESSERA_HOME="+filepath.Join(dir, "home"), "HOME="+dir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// --help exits 0 and prints the command's own usage.
	out, err := run("share", "--help")
	if err != nil {
		t.Fatalf("share --help: %v\n%s", err, out)
	}
	for _, want := range []string{"Usage:", "--ttl", "--single-use", "--revoke", "tessera fetch"} {
		if !strings.Contains(out, want) {
			t.Errorf("share --help missing %q:\n%s", want, out)
		}
	}
	out, err = run("fetch", "--help")
	if err != nil {
		t.Fatalf("fetch --help: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Usage:") || !strings.Contains(out, "fetch <shared-url>") {
		t.Errorf("fetch --help:\n%s", out)
	}

	// Usage errors exit non-zero and never mention the retired-command text.
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"fetch"}, "Usage:"},
		{[]string{"share"}, "Usage:"},
		{[]string{"share", "a.txt", "--ttl", "nope"}, "--ttl \"nope\" is not a positive duration"},
		{[]string{"share", "a.txt", "--ttl", "721h"}, "too long"},
		{[]string{"share", "--list", "--revoke", "abc"}, "--list and --revoke cannot be combined"},
		{[]string{"share", "--list", "--single-use"}, "--single-use applies to a new link only"},
		{[]string{"share", "--list", "a.txt"}, "takes no path"},
	}
	for _, c := range cases {
		out, err := run(c.args...)
		if err == nil {
			t.Errorf("%v: want non-zero exit\n%s", c.args, out)
		}
		if !strings.Contains(out, c.want) {
			t.Errorf("%v: missing %q:\n%s", c.args, c.want, out)
		}
		if strings.Contains(out, "not available yet") {
			t.Errorf("%v: retired-command message:\n%s", c.args, out)
		}
	}

	// With valid arguments and no config, the command reaches the login gate.
	out, err = run("share", "a.txt")
	if err == nil || !strings.Contains(out, "Not logged in") {
		t.Errorf("share a.txt without config: %v\n%s", err, out)
	}
	out, err = run("share", "--list")
	if err == nil || !strings.Contains(out, "Not logged in") {
		t.Errorf("share --list without config: %v\n%s", err, out)
	}
	out, err = run("fetch", "https://example.com/objects/ab/shared")
	if err == nil || !strings.Contains(out, "Not logged in") {
		t.Errorf("fetch without config: %v\n%s", err, out)
	}
}

func TestUploadBlockedErrorFromCanUpload(t *testing.T) {
	// Allowed or unknown: no refusal.
	for _, acct := range []map[string]any{
		{},
		{"readiness": map[string]any{"state": "funded"}},
		{"readiness": map[string]any{"state": "funded", "can_upload": true}},
		{"readiness": map[string]any{"state": "free_trial", "can_upload": true, "free_trial": true}},
	} {
		if err := uploadBlockedError(acct); err != nil {
			t.Errorf("%v: unexpected refusal %v", acct, err)
		}
	}
	// Technical validation used: top-up guidance.
	used := map[string]any{"balance_usd": "0", "readiness": map[string]any{
		"state": "free_trial_active", "can_upload": false, "top_up_required": true, "free_trial": true,
	}}
	err := uploadBlockedError(used)
	if _, ok := asPaymentRequired(err); !ok {
		t.Fatalf("want payment-required guidance, got %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "tessera topup 5") || !strings.Contains(msg, "Technical validation") || strings.Contains(strings.ToLower(msg), "free trial") {
		t.Errorf("guidance: %q", msg)
	}
	// No usable balance.
	zero := map[string]any{"balance_usd": "0", "readiness": map[string]any{
		"state": "top_up_required", "can_upload": false, "top_up_required": true,
	}}
	if err := uploadBlockedError(zero); err == nil || !strings.Contains(err.Error(), "tessera topup 5") {
		t.Errorf("zero balance: %v", err)
	}
	// Not a top-up case: the server's message, no top-up lines.
	paused := map[string]any{"readiness": map[string]any{
		"state": "paused", "can_upload": false, "message": "Account paused by Tessera. Contact info@tessera.storage.",
	}}
	err = uploadBlockedError(paused)
	if err == nil || !strings.Contains(err.Error(), "paused") || strings.Contains(err.Error(), "topup") {
		t.Errorf("paused: %v", err)
	}
}

func TestFolderUploadFailureCountsAndWrapsPayment(t *testing.T) {
	err := folderUploadFailure(1, 11, []uploadError{{RemotePath: "a", Err: errors.New("permission denied")}})
	if err == nil || !strings.Contains(err.Error(), "1 of 11") {
		t.Fatalf("got %v", err)
	}
	pe := &paymentRequiredError{Reason: "insufficient_balance"}
	err = folderUploadFailure(2, 3, []uploadError{{RemotePath: "a", Err: errors.New("x")}, {RemotePath: "b", Err: pe}})
	if _, ok := asPaymentRequired(err); !ok {
		t.Fatalf("payment refusal must stay visible: %v", err)
	}
}
