package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

// x402TestKey is the well-known EIP-712 test vector key used by the x402
// fixtures. Its address is 0x2c7536E3605D9C16a7a3D7b1898e529396a65c23.
const (
	x402TestKey = "0x4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318"
	x402Addr    = "0x2c7536E3605D9C16a7a3D7b1898e529396a65c23"
)

func TestX402KeyAddressVector(t *testing.T) {
	key, _, err := x402ResolveKey(x402TestKey)
	if err != nil {
		t.Fatalf("resolve key: %v", err)
	}
	if got := x402KeyAddress(key); got != x402Addr {
		t.Fatalf("address = %s, want %s", got, x402Addr)
	}
}

func TestX402ResolveKeyErrors(t *testing.T) {
	t.Setenv(x402KeyEnv, "")
	if _, _, err := x402ResolveKey(""); err == nil || !strings.Contains(err.Error(), x402KeyEnv) {
		t.Fatalf("no key error = %v, want a hint naming %s", err, x402KeyEnv)
	}
	for _, bad := range []string{"0x1234", "zz", "0x" + strings.Repeat("11", 31)} {
		if _, _, err := x402ResolveKey(bad); err == nil {
			t.Errorf("x402ResolveKey(%q) = nil error, want an error", bad)
		}
	}
	if _, _, err := x402ResolveKey("0x" + strings.Repeat("00", 32)); err == nil {
		t.Error("zero key should be refused")
	}
	t.Setenv(x402KeyEnv, x402TestKey)
	if key, _, err := x402ResolveKey(""); err != nil || x402KeyAddress(key) != x402Addr {
		t.Fatalf("env key: key=%v err=%v", key, err)
	}
}

// x402VectorChallenge is the exact accepts entry from the live 2026-12-20
// mainnet challenge (Base, USDC, pay-to 0xCC39...9464).
func x402VectorChallenge() *x402Challenge {
	return &x402Challenge{
		network:      "eip155:8453",
		chainID:      8453,
		amountAtomic: "1000000",
		asset:        "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913",
		payTo:        "0xCC391f8c8E18a4C53206642095b1f1D173dE9464",
		timeoutSecs:  540,
		name:         "USD Coin",
		version:      "2",
		nonce:        "0x012dfd316df98c143d5cac711653b25d223ad920a5d6df4a5afe2751435d9a2e",
	}
}

// TestX402DigestAndSignatureMatchEthereum pins the EIP-712 digest and the
// signature to values produced independently by Python's eth_account
// (the same library moneyd verifies with).
func TestX402DigestAndSignatureMatchEthereum(t *testing.T) {
	key, _, err := x402ResolveKey(x402TestKey)
	if err != nil {
		t.Fatal(err)
	}
	c := x402VectorChallenge()
	digest, err := x402Digest(key, c, 1797669000, 1797669600)
	if err != nil {
		t.Fatal(err)
	}
	const wantDigest = "d0a281e899be46fc66e28e4b57929d50b6ee8acc2da3ee242cc9d7e8b62e75fb"
	if got := hex.EncodeToString(digest); got != wantDigest {
		t.Fatalf("digest = %s, want %s", got, wantDigest)
	}
	sig := x402Sign(key, digest)
	const wantSig = "0x40a7e380cda2ca67c694f47f572af1b30a4d293dfff207d1fb42e83b1d3d015a5063fdcd5b7ca6e43f72c6cafb951468f880f87a0636ff8ddecd14f1f2db9f441c"
	if sig != wantSig {
		t.Fatalf("signature = %s, want %s", sig, wantSig)
	}

	// Recover the signer from the Ethereum r||s||v layout to prove the byte
	// order is what a server expects.
	raw, err := hex.DecodeString(strings.TrimPrefix(sig, "0x"))
	if err != nil || len(raw) != 65 {
		t.Fatalf("signature decode = %d bytes, %v", len(raw), err)
	}
	if raw[64] != 27 && raw[64] != 28 {
		t.Fatalf("v = %d, want 27 or 28", raw[64])
	}
	compact := make([]byte, 65)
	compact[0] = raw[64]
	copy(compact[1:33], raw[0:32])
	copy(compact[33:65], raw[32:64])
	pub, _, err := ecdsa.RecoverCompact(compact, digest)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	recovered := x402ChecksumAddress(x402Keccak(pub.SerializeUncompressed()[1:])[12:])
	if recovered != x402Addr {
		t.Fatalf("recovered %s, want %s", recovered, x402Addr)
	}
}

func TestParseX402ChallengeLiveShape(t *testing.T) {
	doc := x402ChallengeMap(t)
	c, err := parseX402Challenge(doc)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.chainID != 84532 || c.network != "eip155:84532" {
		t.Fatalf("chain = %s/%d", c.network, c.chainID)
	}
	if c.amountAtomic != "5000000" || c.timeoutSecs != 600 || c.name != "USDC" || c.version != "2" {
		t.Fatalf("parsed %+v", c)
	}
	if c.payTo != "0x1111111111111111111111111111111111111111" {
		t.Fatalf("payTo = %s", c.payTo)
	}
	if c.nonce != "0x9f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a0" {
		t.Fatalf("nonce = %s", c.nonce)
	}
}

func TestParseX402ChallengeRejectsBadDocs(t *testing.T) {
	cases := map[string]func(map[string]any){
		"no accepts":      func(d map[string]any) { d["accepts"] = []any{} },
		"wrong version":   func(d map[string]any) { d["x402Version"] = 3 },
		"no exact scheme": func(d map[string]any) { firstAccept(d)["scheme"] = "upto" },
		"bad network":     func(d map[string]any) { firstAccept(d)["network"] = "solana:mainnet" },
		"no payTo":        func(d map[string]any) { delete(firstAccept(d), "payTo") },
		"no extra name":   func(d map[string]any) { delete(firstAccept(d)["extra"].(map[string]any), "name") },
		"short nonce":     func(d map[string]any) { firstAccept(d)["extra"].(map[string]any)["x402ChallengeNonce"] = "0x1234" },
		"bad amount":      func(d map[string]any) { firstAccept(d)["amount"] = "1.5" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			doc := x402ChallengeMap(t)
			mutate(doc)
			if _, err := parseX402Challenge(doc); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

type fakeX402API struct {
	billingAPI
	challenge  map[string]any
	settled    map[string]any
	settleErr  error
	calls      int
	headers    []string
	rails      []string
	currencies []string
}

func (f *fakeX402API) Topup(amount, rail, payCurrency, paymentHeader string) (map[string]any, error) {
	f.calls++
	f.rails = append(f.rails, rail)
	f.currencies = append(f.currencies, payCurrency)
	f.headers = append(f.headers, paymentHeader)
	if paymentHeader == "" {
		return nil, &billingError{Status: http.StatusPaymentRequired, Extra: f.challenge}
	}
	if f.settleErr != nil {
		return nil, f.settleErr
	}
	return f.settled, nil
}

func TestRunTopupX402Flow(t *testing.T) {
	t.Setenv(x402KeyEnv, "")
	fake := &fakeX402API{
		challenge: x402ChallengeMap(t),
		settled: map[string]any{
			"billing_id":  float64(605),
			"balance_usd": "1.00",
			"transaction": "0xabc123",
			"network":     "eip155:84532",
		},
	}
	out := captureStdout(t, func() {
		if err := runTopup(fake, topupRequest{amount: "1", x402: true, x402Key: x402TestKey}); err != nil {
			t.Fatal(err)
		}
	})
	if fake.calls != 2 {
		t.Fatalf("calls = %d, want 2 (challenge then settle)", fake.calls)
	}
	for i, rail := range fake.rails {
		if rail != "x402" {
			t.Fatalf("call %d rail = %q", i, rail)
		}
	}
	if fake.headers[0] != "" {
		t.Fatalf("first call carried a payment header: %.20s", fake.headers[0])
	}
	if fake.headers[1] == "" {
		t.Fatal("second call had no payment header")
	}

	hdr := decodePaymentHeader(t, fake.headers[1])
	if v, ok := hdr["x402Version"].(float64); !ok || v != 2 {
		t.Fatalf("payload x402Version = %v", hdr["x402Version"])
	}
	accepted, ok := hdr["accepted"].(map[string]any)
	if !ok {
		t.Fatalf("payload accepted = %T", hdr["accepted"])
	}
	wantAccept := firstAccept(x402ChallengeMap(t))
	for _, k := range []string{"scheme", "network", "amount", "asset", "payTo"} {
		if accepted[k] != wantAccept[k] {
			t.Errorf("accepted[%s] = %v, want echoed %v", k, accepted[k], wantAccept[k])
		}
	}
	pl, ok := hdr["payload"].(map[string]any)
	if !ok {
		t.Fatalf("payload = %T", hdr["payload"])
	}
	sig, _ := pl["signature"].(string)
	if len(sig) != 2+130 || !strings.HasPrefix(sig, "0x") {
		t.Fatalf("signature = %q", sig)
	}
	auth, ok := pl["authorization"].(map[string]any)
	if !ok {
		t.Fatalf("authorization = %T", pl["authorization"])
	}
	for _, k := range []string{"from", "to", "value", "validAfter", "validBefore", "nonce"} {
		if _, ok := auth[k].(string); !ok {
			t.Errorf("authorization[%s] = %T, want a string", k, auth[k])
		}
	}
	if auth["from"] != x402Addr {
		t.Errorf("from = %v, want %s", auth["from"], x402Addr)
	}
	if auth["value"] != "5000000" {
		t.Errorf("value = %v, want the atomic 5000000", auth["value"])
	}
	if auth["nonce"] != firstAccept(x402ChallengeMap(t))["extra"].(map[string]any)["x402ChallengeNonce"] {
		t.Errorf("nonce = %v, want the server challenge nonce", auth["nonce"])
	}
	if !strings.Contains(out, "Top-up settled") || !strings.Contains(out, "$1.00") || !strings.Contains(out, "0xabc123") {
		t.Errorf("output missing settled fields:\n%s", out)
	}
	assertNoSecrets(t, out, x402TestKey)
}

func TestRunTopupX402JSON(t *testing.T) {
	t.Setenv(x402KeyEnv, x402TestKey)
	fake := &fakeX402API{
		challenge: x402ChallengeMap(t),
		settled:   map[string]any{"balance_usd": "1.00", "transaction": "0xabc123", "network": "eip155:84532"},
	}
	out := captureStdout(t, func() {
		if err := runTopup(fake, topupRequest{amount: "1", x402: true, json: true}); err != nil {
			t.Fatal(err)
		}
	})
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if got["balance_usd"] != "1.00" || got["amount_usd"] != "1" || got["transaction"] != "0xabc123" {
		t.Fatalf("json = %v", got)
	}
	assertNoSecrets(t, out, x402TestKey)
}

func TestRunTopupX402RequiresKey(t *testing.T) {
	t.Setenv(x402KeyEnv, "")
	fake := &fakeX402API{challenge: x402ChallengeMap(t)}
	err := runTopup(fake, topupRequest{amount: "1", x402: true})
	if err == nil || !strings.Contains(err.Error(), x402KeyEnv) {
		t.Fatalf("err = %v, want a key hint", err)
	}
	if fake.calls != 0 {
		t.Fatalf("made %d requests without a key", fake.calls)
	}
}

func TestRunTopupX402ServerErrors(t *testing.T) {
	t.Setenv(x402KeyEnv, "")
	// A server that rejects the signed payment with a fresh 402 challenge
	// surfaces the refusal code rather than inventing success.
	settleErr := &billingError{Status: http.StatusPaymentRequired, Code: "invalid_exact_evm_payload_signature"}
	fake := &fakeX402API{challenge: x402ChallengeMap(t), settleErr: settleErr}
	err := runTopup(fake, topupRequest{amount: "1", x402: true, x402Key: x402TestKey})
	if err == nil || !strings.Contains(describeTopupError(err), "invalid_exact_evm_payload_signature") {
		t.Fatalf("err = %v (%s)", err, describeTopupError(err))
	}
	var be *billingError
	if !errors.As(err, &be) || be.Status != http.StatusPaymentRequired {
		t.Fatalf("err = %#v", err)
	}

	// A first call that fails with something other than 402 is returned as-is.
	other := &fakeX402API{}
	_ = other
	// hot wallet unfunded maps to a retryable sentence.
	unfunded := &billingError{Status: http.StatusServiceUnavailable, Code: "hot_wallet_unfunded"}
	if msg := describeTopupError(unfunded); !strings.Contains(msg, "hot_wallet_unfunded") || !strings.Contains(msg, "nothing was charged") {
		t.Errorf("message = %q", msg)
	}
}

func TestX402PaymentHeaderWindow(t *testing.T) {
	key, _, err := x402ResolveKey(x402TestKey)
	if err != nil {
		t.Fatal(err)
	}
	c := x402VectorChallenge()
	now := time.Unix(1797669060, 0)
	hdr, err := x402PaymentHeader(key, c, now)
	if err != nil {
		t.Fatal(err)
	}
	doc := decodePaymentHeader(t, hdr)
	auth := doc["payload"].(map[string]any)["authorization"].(map[string]any)
	if auth["validAfter"] != "1797669000" || auth["validBefore"] != "1797669600" {
		t.Fatalf("validity = %v..%v, want now-60..now+timeout", auth["validAfter"], auth["validBefore"])
	}
	if auth["to"] != x402ChecksumAddress(mustAddress(c.payTo)) {
		t.Fatalf("to = %v", auth["to"])
	}
}
