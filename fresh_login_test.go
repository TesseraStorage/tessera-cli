package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// freshGateServer mimics the moneyd step-up gate: a session cookie gets 403
// fresh_login_required on the gated route; a bearer key without a cookie
// passes. It records what each request carried.
type freshGateCall struct {
	path, cookie, auth, origin, body string
}

func freshGateServer(t *testing.T, calls *[]freshGateCall) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := freshGateCall{path: r.URL.Path, auth: r.Header.Get("Authorization"), origin: r.Header.Get("Origin")}
		if ck, err := r.Cookie(sessionCookieName); err == nil {
			c.cookie = ck.Value
		}
		b, _ := io.ReadAll(r.Body)
		c.body = string(b)
		*calls = append(*calls, c)
		w.Header().Set("Content-Type", "application/json")
		if c.cookie != "" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"detail":{"error":"fresh_login_required","message":"Sign in again to continue. This action needs a login from the last 10 minutes."}}`)
			return
		}
		switch r.URL.Path {
		case "/auth/dashboard-link":
			fmt.Fprint(w, `{"url":"https://example.test/login?t=x"}`)
		default:
			fmt.Fprint(w, `{"ok":true}`)
		}
	}))
}

func TestFreshLoginRetriesWithAgentKey(t *testing.T) {
	testConfigHome(t)
	var calls []freshGateCall
	srv := freshGateServer(t, &calls)
	defer srv.Close()

	cfg := &Config{IndexerURL: defaultIndexer, BillingAPIURL: srv.URL, BillingSession: "sess-old", BillingAgentKey: "tsk_live"}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	api := newBillingAPI(cfg)

	url, err := api.DashboardLink()
	if err != nil || url == "" {
		t.Fatalf("DashboardLink() = %q, %v; want the link via the API key", url, err)
	}
	if _, err := api.PurgeData(); err != nil {
		t.Fatalf("PurgeData() error = %v", err)
	}
	if _, err := api.DeleteAccount("TESS-1"); err != nil {
		t.Fatalf("DeleteAccount() error = %v", err)
	}
	if len(calls) != 6 {
		t.Fatalf("got %d requests, want 3 cookie attempts + 3 bearer retries: %+v", len(calls), calls)
	}
	for i := 0; i < len(calls); i += 2 {
		first, retry := calls[i], calls[i+1]
		if first.cookie != "sess-old" || first.auth != "" {
			t.Fatalf("%s: first attempt cookie=%q auth=%q, want the session", first.path, first.cookie, first.auth)
		}
		if retry.path != first.path || retry.cookie != "" || retry.origin != "" || retry.auth != "Bearer tsk_live" {
			t.Fatalf("%s: retry %+v, want the same route with only the bearer key", first.path, retry)
		}
		if retry.body != first.body {
			t.Fatalf("%s: retry body %q, want %q", first.path, retry.body, first.body)
		}
	}
	if !strings.Contains(calls[5].body, "TESS-1") {
		t.Fatalf("delete retry lost its body: %q", calls[5].body)
	}
	// The session is still valid for everything else, so it is kept.
	saved, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if saved.BillingSession != "sess-old" || saved.BillingAgentKey != "tsk_live" {
		t.Fatalf("credentials changed: session=%q key=%q", saved.BillingSession, saved.BillingAgentKey)
	}
}

func TestFreshLoginWithoutAgentKeyAsksToSignIn(t *testing.T) {
	testConfigHome(t)
	var calls []freshGateCall
	srv := freshGateServer(t, &calls)
	defer srv.Close()

	cfg := &Config{IndexerURL: defaultIndexer, BillingAPIURL: srv.URL, BillingSession: "sess-old"}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	_, err := newBillingAPI(cfg).DashboardLink()
	var be *billingError
	if !errors.As(err, &be) || be.Status != http.StatusForbidden || be.Code != freshLoginCode {
		t.Fatalf("error = %v (%T), want the 403 fresh_login_required billingError", err, err)
	}
	for _, s := range []string{err.Error(), describeBillingError(err)} {
		if !strings.HasPrefix(s, "Sign in again to continue") || !strings.Contains(s, "tessera login --email") {
			t.Fatalf("message = %q, want the plain sign-in guidance", s)
		}
		if strings.Contains(s, "HTTP 403") {
			t.Fatalf("message = %q, should not show the raw HTTP error", s)
		}
	}
	if len(calls) != 1 {
		t.Fatalf("got %d requests, want 1 (no key to retry with)", len(calls))
	}
	saved, _ := loadConfig()
	if saved.BillingSession != "sess-old" {
		t.Fatalf("a 403 must not drop the session: %q", saved.BillingSession)
	}
}

func TestOtherForbiddenNotRetried(t *testing.T) {
	testConfigHome(t)
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"detail":{"error":"account_closed"}}`)
	}))
	defer srv.Close()
	cfg := &Config{IndexerURL: defaultIndexer, BillingAPIURL: srv.URL, BillingSession: "s", BillingAgentKey: "tsk_k"}
	_, err := newBillingAPI(cfg).PurgeData()
	var be *billingError
	if !errors.As(err, &be) || be.Code != "account_closed" || n != 1 {
		t.Fatalf("error = %v after %d requests, want one account_closed", err, n)
	}
}
