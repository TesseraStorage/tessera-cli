package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"go.sia.tech/core/types"
	siastorage "go.sia.tech/siastorage"
)

func TestNoteHostDropoutRecordsAndLogs(t *testing.T) {
	t.Setenv("TESSERA_LOG_SHARD_FAILURES", "1")
	r := &Remote{}
	var host types.PublicKey
	host[0] = 0xab
	stderr, restore := captureStderr(t)
	r.noteHostDropout(siastorage.HostDropout{
		HostKey:   host,
		SlabIndex: 4,
		Kind:      siastorage.ShardFailureTransport,
		Reason:    "timeout",
	})
	restore()
	got := r.shardFailures()
	if len(got) != 1 || got[0].Slab != 4 || got[0].Kind != "transport" || got[0].Reason != "timeout" {
		t.Fatalf("recorded %+v", got)
	}
	line := stderr.String()
	if !strings.Contains(line, "SHARDFAIL host="+host.String()+" slab=4 kind=transport reason=\"timeout\"") {
		t.Fatalf("stderr = %q", line)
	}
}

func TestFundsErrorIsNotAHostShortage(t *testing.T) {
	shortage := errors.New("failed to upload slab: shard upload failed: no more hosts available")
	if isFundsError(shortage) {
		t.Fatal("host shortage classified as funds")
	}
	if got := explainTransferError(nil, shortage, true); got.Error() != shortage.Error() {
		t.Fatalf("shortage rewritten: %v", got)
	}
	funds := errors.New("failed to upload slab: shard upload failed: not enough funds")
	if !isFundsError(funds) {
		t.Fatal("funds error not classified")
	}
	msg := explainTransferError(nil, funds, true).Error()
	if !strings.Contains(msg, "tessera topup 5") || strings.Contains(msg, "no more hosts") {
		t.Fatalf("funds explanation = %q", msg)
	}
}

func TestUploadJSONIncludesShardFailures(t *testing.T) {
	uploadResults.Uploaded = nil
	uploadResults.Failed = nil
	uploadResults.ShardFailures = []shardFailure{{Host: "aa", Slab: 2, Kind: "transport", Reason: "timeout"}}
	t.Cleanup(func() {
		uploadResults.Uploaded = nil
		uploadResults.Failed = nil
		uploadResults.ShardFailures = nil
	})
	var buf bytes.Buffer
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	emitUploadJSON(nil)
	w.Close()
	os.Stdout = old
	_, _ = io.Copy(&buf, r)
	if !strings.Contains(buf.String(), `"shard_failures"`) || !strings.Contains(buf.String(), `"kind": "transport"`) {
		t.Fatalf("json = %s", buf.String())
	}
}

func captureStderr(t *testing.T) (*bytes.Buffer, func()) {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	buf := &bytes.Buffer{}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(buf, r)
		close(done)
	}()
	return buf, func() {
		w.Close()
		os.Stderr = old
		<-done
	}
}
