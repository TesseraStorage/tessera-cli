package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type flakyRT struct {
	fails int
	calls int
	err   error
}

func (f *flakyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls++
	if f.calls <= f.fails {
		return nil, f.err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Request: req}, nil
}

func TestRetryTransportRetriesIdempotentEOF(t *testing.T) {
	f := &flakyRT{fails: 2, err: io.EOF}
	rt := &retryTransport{next: f}
	req, _ := http.NewRequest(http.MethodGet, "https://example.invalid/x", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil || resp.StatusCode != 200 || f.calls != 3 {
		t.Fatalf("resp=%v err=%v calls=%d", resp, err, f.calls)
	}
}

func TestRetryTransportNeverRetriesPOST(t *testing.T) {
	f := &flakyRT{fails: 1, err: io.EOF}
	rt := &retryTransport{next: f}
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid/x", strings.NewReader("{}"))
	if _, err := rt.RoundTrip(req); err == nil || f.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, f.calls)
	}
}

func TestRetryTransportStopsOnPermanentError(t *testing.T) {
	f := &flakyRT{fails: 5, err: errors.New("x509: certificate signed by unknown authority")}
	rt := &retryTransport{next: f}
	req, _ := http.NewRequest(http.MethodGet, "https://example.invalid/x", nil)
	if _, err := rt.RoundTrip(req); err == nil || f.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, f.calls)
	}
}

func TestIsTransientNetErr(t *testing.T) {
	for _, e := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, errors.New(`Get "https://x": EOF`)} {
		if !isTransientNetErr(e) {
			t.Errorf("%v should be transient", e)
		}
	}
	for _, e := range []error{context.Canceled, context.DeadlineExceeded, errors.New("401 unauthorized"), errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")} {
		if isTransientNetErr(e) {
			t.Errorf("%v should not be transient", e)
		}
	}
}

func TestRedactURLs(t *testing.T) {
	in := `Get "https://index.tessera.storage/objects/abc?SiaIdx-Signature=deadbeef&SiaIdx-ValidUntil=1": EOF`
	got := redactURLs(in)
	if strings.Contains(got, "deadbeef") || !strings.Contains(got, "https://index.tessera.storage/objects/abc?<redacted>") {
		t.Fatalf("got %q", got)
	}
}

func TestConnectionHint(t *testing.T) {
	if h := connectionHint(io.EOF); strings.Contains(h, "tessera login") {
		t.Fatalf("network error must not suggest login: %q", h)
	}
	if h := connectionHint(errors.New("401 Unauthorized")); !strings.Contains(h, "tessera login") {
		t.Fatalf("auth error should suggest login: %q", h)
	}
}

func TestCommandHelpCoversFileCommands(t *testing.T) {
	for _, c := range []string{"upload", "put", "download", "get", "delete", "rm"} {
		if commandHelp[c] == "" {
			t.Errorf("no --help text for %s", c)
		}
	}
	for _, c := range []string{"share", "fetch", "sync", "folder"} {
		if commandHelp[c] != "" {
			t.Errorf("%s is not available yet and must have no --help text", c)
		}
	}
	if !strings.Contains(commandHelp["upload"], "--as") || !strings.Contains(commandHelp["upload"], "--quiet") {
		t.Error("upload help must document --as and --quiet")
	}
	if !strings.Contains(commandHelp["upload"], "technical validation") || !strings.Contains(commandHelp["upload"], "40 MiB") || !strings.Contains(commandHelp["upload"], "any size") {
		t.Error("upload help must describe the technical-validation size limit and paid uploads")
	}
	if !strings.Contains(usageText, "--as <remote-path>") {
		t.Error("top-level help must document upload --as")
	}
}

// TestMvHelpDescribesCurrentCopyOnly locks the mv help and README to what
// cmdMv does: Reattach the current index entry only. An earlier version, if
// any, becomes the file at the old path; the old path is not marked deleted.
func TestMvHelpDescribesCurrentCopyOnly(t *testing.T) {
	const sentence = "It moves only the current copy. If the file has an earlier version, the newest earlier version becomes the current file at the old path; otherwise the old path is empty."
	help := strings.Join(strings.Fields(commandHelp["mv"]), " ")
	if !strings.Contains(help, sentence) {
		t.Fatalf("mv help = %q, want %q", help, sentence)
	}
	if strings.Contains(help, "marked deleted") {
		t.Fatalf("mv help still says the old path is marked deleted: %q", help)
	}
	if commandHelp["move"] != commandHelp["mv"] || commandHelp["rename"] != commandHelp["mv"] {
		t.Fatal("move and rename must show the same help as mv")
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(readme)), " ")
	if !strings.Contains(text, sentence) {
		t.Fatal("README mv row does not describe moving only the current copy")
	}
	if strings.Contains(text, "old path is marked deleted") {
		t.Fatal("README still says the old path is marked deleted")
	}
}

func TestReadinessNoticeShownOncePerState(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	p := readinessCachePath()
	if p == "" {
		t.Skip("no config dir")
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	c := readinessCache{CheckedAt: time.Now(), State: "top_up_required", Message: "Uploads: blocked until you top up"}
	data := []byte(`{"checked_at":"` + c.CheckedAt.Format(time.RFC3339Nano) + `","state":"top_up_required","message":"Uploads: blocked until you top up"}`)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{BillingAgentKey: "tsk_test"}
	if credentialLabel(cfg) == "" {
		t.Skip("credentialLabel needs a different field")
	}
	if first := readinessNotice(cfg); first == "" {
		t.Fatal("first notice should print")
	}
	if second := readinessNotice(cfg); second != "" {
		t.Fatalf("unchanged state printed again: %q", second)
	}
}

func TestConfigOmitsEmptyPhraseFields(t *testing.T) {
	b, err := json.Marshal(&Config{IndexerURL: "https://x", AppID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "phrase_encrypted") || strings.Contains(string(b), "phrase_salt") {
		t.Fatalf("empty phrase fields serialized: %s", b)
	}
}
