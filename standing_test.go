package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// blockingAccountAPI lets a test hold the GET /account call open while a
// transfer would be running, proving the lookup starts in the background and
// the warning is only printed after the lookup finishes.
type blockingAccountAPI struct {
	billingAPI
	started chan struct{}
	release chan struct{}
	acct    map[string]any
	err     error
}

func (b *blockingAccountAPI) Account() (map[string]any, error) {
	close(b.started)
	<-b.release
	return b.acct, b.err
}

func stubStandingConfig(t *testing.T) {
	t.Helper()
	testConfigHome(t)
	if err := saveConfig(&Config{
		IndexerURL:      defaultIndexer,
		BillingAPIURL:   defaultBillingURL,
		BillingAgentKey: "tsk_secret",
	}); err != nil {
		t.Fatal(err)
	}
}

func stubStandingBillingClient(t *testing.T, api billingAPI) {
	t.Helper()
	orig := newBillingClient
	newBillingClient = func(*Config) billingAPI { return api }
	t.Cleanup(func() { newBillingClient = orig })
}

// TestStandingCheckRunsConcurrentlyAndPrintsOnWait pins the concurrent standing
// lookup: startStandingCheck returns while the GET /account is still in
// flight, and printIfNotGood waits for it and then prints the sentence.
func TestStandingCheckRunsConcurrentlyAndPrintsOnWait(t *testing.T) {
	stubStandingConfig(t)
	const sentence = "WARNING: Account balance is low. Top up soon."
	fake := &blockingAccountAPI{
		started: make(chan struct{}),
		release: make(chan struct{}),
		acct: map[string]any{"standing": map[string]any{
			"code":     "low",
			"sentence": sentence,
		}},
	}
	stubStandingBillingClient(t, fake)

	lookup := startStandingCheck()
	select {
	case <-fake.started:
	case <-time.After(2 * time.Second):
		t.Fatal("standing lookup did not start in the background")
	}

	returned := make(chan struct{})
	out := captureStdout(t, func() {
		go func() {
			lookup.printIfNotGood()
			close(returned)
		}()
		select {
		case <-returned:
			t.Error("printIfNotGood returned before the standing lookup finished")
		case <-time.After(30 * time.Millisecond):
		}
		close(fake.release)
		<-returned
	})
	if got := strings.TrimSpace(out); got != sentence {
		t.Fatalf("printed %q, want %q", got, sentence)
	}
}

// TestStandingCheckGoodAndFailureStaySilent: good standing and a failed lookup
// both print nothing, so the post-transfer warning never breaks a successful
// transfer.
func TestStandingCheckGoodAndFailureStaySilent(t *testing.T) {
	t.Run("good", func(t *testing.T) {
		stubStandingConfig(t)
		stubStandingBillingClient(t, &fakeAccountAPI{acct: map[string]any{"standing": map[string]any{
			"code":     "good",
			"sentence": "Account in good standing.",
		}}})
		lookup := startStandingCheck()
		out := captureStdout(t, func() { lookup.printIfNotGood() })
		if out != "" {
			t.Fatalf("good standing printed %q, want silence", out)
		}
	})

	t.Run("fetch failure", func(t *testing.T) {
		stubStandingConfig(t)
		stubStandingBillingClient(t, &fakeAccountAPI{err: errors.New("network down")})
		lookup := startStandingCheck()
		out := captureStdout(t, func() { lookup.printIfNotGood() })
		if out != "" {
			t.Fatalf("failed lookup printed %q, want silence", out)
		}
	})
}
