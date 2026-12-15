package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// fakeCardAPI adds the public minimums endpoint to fakeDirectAPI so the card
// pre-check can be exercised.
type fakeCardAPI struct {
	*fakeDirectAPI
	minimumsCalls int
	minimumsResp  map[string]any
	minimumsErr   error
}

func (f *fakeCardAPI) TopupMinimums(payCurrency string) (map[string]any, error) {
	f.minimumsCalls++
	return f.minimumsResp, f.minimumsErr
}

func cardTopupResponse() map[string]any {
	return map[string]any{
		"payment_intent_id": float64(540),
		"invoice_url":       "https://checkout.airwallex.com/#/standalone/checkout?intent_id=int_x&client_secret=cs_x&currency=USD",
		"client_secret":     "cs_x",
		"expires_at":        "2026-12-16T17:00:00Z",
		"amount_usd":        "5.00",
		"rail":              "airwallex",
		"status":            "pending",
	}
}

func cardMinimums() map[string]any {
	return map[string]any{
		"rails": map[string]any{
			"airwallex": map[string]any{
				"enabled":     true,
				"minimum_usd": "5.00",
				"asset":       "Card (USD)",
			},
		},
	}
}

func TestParseTopupCardFlags(t *testing.T) {
	got, err := parseTopupArgs([]string{"12.50", "--card"})
	if err != nil {
		t.Fatalf("parseTopupArgs: %v", err)
	}
	if !got.card || got.amount != "12.50" || got.invoice || got.payCurrency != "" {
		t.Fatalf("unexpected request: %+v", got)
	}

	got, err = parseTopupArgs([]string{"5", "--card", "--json", "--no-wait"})
	if err != nil {
		t.Fatalf("parseTopupArgs: %v", err)
	}
	if !got.card || !got.json || !got.noWait {
		t.Fatalf("unexpected request: %+v", got)
	}

	bad := []struct {
		name string
		args []string
		want string
	}{
		{"invoice conflict", []string{"5", "--card", "--invoice"}, "--card and --invoice conflict"},
		{"asset conflict", []string{"5", "--card", "--asset", "btc"}, "--card pays in USD by card"},
		{"coin conflict", []string{"5", "--card", "--coin", "xmr"}, "--card pays in USD by card"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseTopupArgs(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestRunTopupCardCreatesIntentOnAirwallexRail(t *testing.T) {
	api := &fakeCardAPI{fakeDirectAPI: &fakeDirectAPI{topupResp: cardTopupResponse()}}
	api.minimumsResp = cardMinimums()
	req := topupRequest{amount: "5.00", card: true, noWait: true}

	var out string
	out = captureStdout(t, func() {
		if err := runTopup(api, req); err != nil {
			t.Fatalf("runTopup: %v", err)
		}
	})
	if api.topupRail != "airwallex" {
		t.Fatalf("rail = %q, want airwallex", api.topupRail)
	}
	if api.topupCurrency != "" || api.topupMode != "" || api.topupAmount != "5.00" {
		t.Fatalf("unexpected call: currency=%q mode=%q amount=%q", api.topupCurrency, api.topupMode, api.topupAmount)
	}
	for _, want := range []string{"Top-up card page created (Airwallex)", "540", "$5.00", "checkout.airwallex.com", "credited after the card payment"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunTopupCardJSON(t *testing.T) {
	api := &fakeCardAPI{fakeDirectAPI: &fakeDirectAPI{topupResp: cardTopupResponse()}}
	api.minimumsResp = cardMinimums()
	req := topupRequest{amount: "5.00", card: true, json: true, noWait: true}

	var doc map[string]any
	text := captureStdout(t, func() {
		if err := runTopup(api, req); err != nil {
			t.Fatalf("runTopup: %v", err)
		}
	})
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, text)
	}
	if doc["rail"] != "airwallex" {
		t.Fatalf("rail = %v", doc["rail"])
	}
	if doc["client_secret"] != "cs_x" {
		t.Fatalf("client_secret = %v", doc["client_secret"])
	}
	if !strings.Contains(doc["invoice_url"].(string), "checkout.airwallex.com") {
		t.Fatalf("invoice_url = %v", doc["invoice_url"])
	}
}

func TestRunTopupCardWaitCredits(t *testing.T) {
	stubPolling(t)
	api := &fakeCardAPI{fakeDirectAPI: &fakeDirectAPI{
		topupResp:   cardTopupResponse(),
		statusResp:  map[string]any{"status": "completed", "credited_usd": "5.00"},
		accountResp: map[string]any{"balance_usd": "25.00"},
	}}
	api.minimumsResp = cardMinimums()
	req := topupRequest{amount: "5.00", card: true, wait: true}

	var out string
	out = captureStdout(t, func() {
		if err := runTopup(api, req); err != nil {
			t.Fatalf("runTopup: %v", err)
		}
	})
	if api.statusCalls != 1 {
		t.Fatalf("status calls = %d, want 1", api.statusCalls)
	}
	for _, want := range []string{"Waiting for payment", "Credited $5.00", "balance $25.00"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunTopupCardRefusesBelowServerMinimum(t *testing.T) {
	min := cardMinimums()
	rails := min["rails"].(map[string]any)
	rails["airwallex"].(map[string]any)["minimum_usd"] = "10.00"
	api := &fakeCardAPI{fakeDirectAPI: &fakeDirectAPI{topupResp: cardTopupResponse()}}
	api.minimumsResp = min
	req := topupRequest{amount: "5.00", card: true, noWait: true}

	err := runTopup(api, req)
	if err == nil {
		t.Fatal("want below_asset_minimum error")
	}
	if api.topupCalls != 0 {
		t.Fatalf("topup calls = %d, want 0", api.topupCalls)
	}
	msg := describeTopupError(err)
	for _, want := range []string{"below_asset_minimum", "card minimum is $10.00", "nothing was created"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message missing %q: %s", want, msg)
		}
	}
}

func TestRunTopupCardUnconfigured(t *testing.T) {
	api := &fakeCardAPI{fakeDirectAPI: &fakeDirectAPI{
		topupResp: cardTopupResponse(),
		topupErr:  &billingError{Status: http.StatusServiceUnavailable, Code: "payments_unconfigured"},
	}}
	api.minimumsResp = cardMinimums()
	req := topupRequest{amount: "5.00", card: true, noWait: true}

	err := runTopup(api, req)
	if err == nil {
		t.Fatal("want payments_unconfigured error")
	}
	if msg := describeTopupError(err); !strings.Contains(msg, "payments are not configured") {
		t.Fatalf("message = %q", msg)
	}
}

func TestRunTopupCardMissingPageURL(t *testing.T) {
	resp := cardTopupResponse()
	delete(resp, "invoice_url")
	api := &fakeCardAPI{fakeDirectAPI: &fakeDirectAPI{topupResp: resp}}
	api.minimumsResp = cardMinimums()
	req := topupRequest{amount: "5.00", card: true, noWait: true}

	err := runTopup(api, req)
	if err == nil || !strings.Contains(err.Error(), "no card page URL") {
		t.Fatalf("want missing card page error, got %v", err)
	}
}

func TestMoneyLabelFormatsNumericAmount(t *testing.T) {
	if got := moneyLabel("5"); got != "5.00" {
		t.Fatalf("moneyLabel(5) = %q, want 5.00", got)
	}
	if got := moneyLabel("5.00"); got != "5.00" {
		t.Fatalf("moneyLabel(5.00) = %q", got)
	}
	if got := moneyLabel("—"); got != "—" {
		t.Fatalf("moneyLabel(—) = %q", got)
	}
}

func TestTopupHelpDocumentsCard(t *testing.T) {
	for _, want := range []string{"--card", "Airwallex", "USD only", "Card payment"} {
		if !strings.Contains(topupHelp, want) {
			t.Fatalf("help missing %q", want)
		}
	}
}
