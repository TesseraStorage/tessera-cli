package main

// x402 top-up: pay for a top-up with USDC on Base over the x402 protocol
// (HTTP 402). The flow is client-signed and server-settled:
//
//  1. Ask POST /billing/topup (rail x402) without a payment header. The server
//     answers 402 with a PaymentRequired v2 document carrying an accepts entry
//     (network, USDC contract, pay-to address, amount, timeout) and a
//     server-issued nonce in extra.x402ChallengeNonce.
//  2. Sign an EIP-712 EIP-3009 TransferWithAuthorization with the wallet key
//     for that exact amount, payee, validity window and nonce.
//  3. Re-post the top-up with the base64 payment payload in PAYMENT-SIGNATURE.
//     The server verifies the signature, submits the USDC transfer on chain
//     from its hot wallet, and credits the balance (200 with balance_usd and
//     transaction).
//
// The key is read from --x402-key or TESSERA_X402_PRIVATE_KEY. It is never
// printed. No RPC endpoint is needed client-side: the server broadcasts.

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

// x402KeyEnv names the environment variable holding the EVM wallet key used
// for x402 top-ups. --x402-key overrides it.
const x402KeyEnv = "TESSERA_X402_PRIVATE_KEY"

// x402VerifyContractName is the EIP-712 type used by EIP-3009
// transferWithAuthorization (exact scheme).
var (
	x402DomainTypeHash   = x402Keccak([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	x402TransferTypeHash = x402Keccak([]byte("TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"))
)

func x402Keccak(parts ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// x402Word left-pads b to a 32-byte EIP-712 word.
func x402Word(b []byte) []byte {
	w := make([]byte, 32)
	if len(b) > 32 {
		b = b[len(b)-32:]
	}
	copy(w[32-len(b):], b)
	return w
}

// x402UintWord encodes a non-negative integer as a 32-byte big-endian word.
func x402UintWord(v int64) []byte {
	w := make([]byte, 32)
	if v > 0 {
		for i := 31; i >= 0 && v > 0; i-- {
			w[i] = byte(v)
			v >>= 8
		}
	} else if v < 0 {
		// negative values are not expected in the x402 fields;
		// encode as two's complement via the uint64 conversion
		u := uint64(v)
		for i := 31; i >= 0; i-- {
			w[i] = byte(u)
			u >>= 8
		}
	}
	return w
}

// x402BigUintWord encodes a big integer as a 32-byte big-endian word.
func x402BigUintWord(v string) ([]byte, error) {
	n, ok := new(big.Int).SetString(strings.TrimSpace(v), 10)
	if !ok || n.Sign() < 0 || n.BitLen() > 256 {
		return nil, fmt.Errorf("%q is not a non-negative whole number", v)
	}
	w := make([]byte, 32)
	n.FillBytes(w)
	return w, nil
}

// x402AddressBytes validates and decodes a 0x-prefixed 20-byte address.
func x402AddressBytes(addr string) ([]byte, error) {
	h := strings.TrimSpace(addr)
	h = strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X")
	if len(h) != 40 {
		return nil, fmt.Errorf("%q is not a 20-byte hex address", addr)
	}
	b, err := hex.DecodeString(h)
	if err != nil {
		return nil, fmt.Errorf("%q is not a 20-byte hex address", addr)
	}
	return b, nil
}

// x402HexBytes decodes 0x-prefixed hex of the given byte length.
func x402HexBytes(raw string, want int, what string) ([]byte, error) {
	h := strings.TrimSpace(raw)
	h = strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X")
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != want {
		return nil, fmt.Errorf("x402 challenge has a malformed %s (%q)", what, raw)
	}
	return b, nil
}

// x402ChecksumAddress renders an address in EIP-55 mixed case.
func x402ChecksumAddress(addr []byte) string {
	lower := hex.EncodeToString(addr)
	h := x402Keccak([]byte(lower))
	out := []byte(lower)
	for i := range out {
		if out[i] < 'a' || out[i] > 'f' {
			continue
		}
		nib := h[i/2] >> 4
		if i%2 == 1 {
			nib = h[i/2] & 0x0f
		}
		if nib >= 8 {
			out[i] -= 'a' - 'A'
		}
	}
	return "0x" + string(out)
}

// x402KeyAddress derives the wallet address for a secp256k1 private key.
func x402KeyAddress(key *secp256k1.PrivateKey) string {
	pub := key.PubKey().SerializeUncompressed() // 0x04 || X || Y
	return x402ChecksumAddress(x402Keccak(pub[1:])[12:])
}

// x402ResolveKey loads the signing key: --x402-key, then TESSERA_X402_PRIVATE_KEY.
func x402ResolveKey(flagValue string) (*secp256k1.PrivateKey, string, error) {
	raw := strings.TrimSpace(flagValue)
	source := "--x402-key"
	if raw == "" {
		source = x402KeyEnv
		raw = strings.TrimSpace(os.Getenv(x402KeyEnv))
	}
	if raw == "" {
		return nil, source, fmt.Errorf("--x402 pays with USDC on Base in the x402 scheme and needs an EVM wallet key: pass --x402-key <0x...> or set %s", x402KeyEnv)
	}
	h := strings.TrimPrefix(strings.TrimPrefix(raw, "0x"), "0X")
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != 32 {
		return nil, source, fmt.Errorf("%s must be a 32-byte (64 hex digit) wallet private key", source)
	}
	n := new(big.Int).SetBytes(b)
	if n.Sign() == 0 || n.Cmp(secp256k1.Params().N) >= 0 {
		return nil, source, fmt.Errorf("%s is not a valid secp256k1 private key (must be between 1 and the curve order)", source)
	}
	return secp256k1.PrivKeyFromBytes(b), source, nil
}

// x402Challenge is the parsed accepts entry of a PaymentRequired v2 document.
type x402Challenge struct {
	accepted     map[string]any
	network      string
	chainID      int64
	amountAtomic string
	asset        string
	payTo        string
	timeoutSecs  int64
	name         string
	version      string
	nonce        string
}

// parseX402Challenge picks the exact/eip155 payment option out of a 402 body.
func parseX402Challenge(doc map[string]any) (*x402Challenge, error) {
	if doc == nil {
		return nil, errors.New("the server returned a 402 without an x402 challenge body")
	}
	if v, ok := doc["x402Version"]; ok {
		if n, ok := x402Int(v); !ok || n != 2 {
			return nil, fmt.Errorf("the server speaks x402 version %v; this CLI needs version 2", v)
		}
	}
	accepts, ok := doc["accepts"].([]any)
	if !ok || len(accepts) == 0 {
		return nil, errors.New("the server's 402 response has no x402 payment option (no accepts list)")
	}
	for _, entry := range accepts {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if scheme, _ := m["scheme"].(string); scheme != "exact" {
			continue
		}
		network, _ := m["network"].(string)
		if !strings.HasPrefix(network, "eip155:") {
			continue
		}
		chain, err := strconv.ParseInt(strings.TrimPrefix(network, "eip155:"), 10, 64)
		if err != nil || chain <= 0 {
			continue
		}
		c := &x402Challenge{accepted: m, network: network, chainID: chain}
		c.amountAtomic, _ = m["amount"].(string)
		if _, ok := x402Int64(c.amountAtomic); !ok {
			return nil, errors.New("x402 challenge has no atomic amount (accepts[].amount)")
		}
		c.asset, _ = m["asset"].(string)
		if _, err := x402AddressBytes(c.asset); err != nil {
			return nil, fmt.Errorf("x402 challenge asset: %w", err)
		}
		c.payTo, _ = m["payTo"].(string)
		if _, err := x402AddressBytes(c.payTo); err != nil {
			return nil, fmt.Errorf("x402 challenge payTo: %w", err)
		}
		timeout, ok := x402Int(m["maxTimeoutSeconds"])
		if !ok || timeout <= 0 {
			timeout = 600
		}
		c.timeoutSecs = timeout
		extra, _ := m["extra"].(map[string]any)
		c.name, _ = extra["name"].(string)
		c.version, _ = extra["version"].(string)
		c.nonce, _ = extra["x402ChallengeNonce"].(string)
		if c.name == "" || c.version == "" {
			return nil, errors.New("x402 challenge is missing the token's EIP-712 name/version (accepts[].extra)")
		}
		if _, err := x402HexBytes(c.nonce, 32, "challenge nonce"); err != nil {
			return nil, err
		}
		return c, nil
	}
	return nil, errors.New("the x402 challenge has no 'exact' payment option on an eip155 network")
}

// x402Digest computes the EIP-712 digest for an EIP-3009
// TransferWithAuthorization message.
func x402Digest(key *secp256k1.PrivateKey, c *x402Challenge, validAfter, validBefore int64) ([]byte, error) {
	assetB, _ := x402AddressBytes(c.asset)
	toB, _ := x402AddressBytes(c.payTo)
	fromB, _ := x402AddressBytes(x402KeyAddress(key))
	nonceB, _ := x402HexBytes(c.nonce, 32, "challenge nonce")
	valueW, err := x402BigUintWord(c.amountAtomic)
	if err != nil {
		return nil, err
	}
	domain := x402Keccak(
		x402DomainTypeHash,
		x402Keccak([]byte(c.name)),
		x402Keccak([]byte(c.version)),
		x402UintWord(c.chainID),
		x402Word(assetB),
	)
	message := x402Keccak(
		x402TransferTypeHash,
		x402Word(fromB),
		x402Word(toB),
		valueW,
		x402UintWord(validAfter),
		x402UintWord(validBefore),
		x402Word(nonceB),
	)
	return x402Keccak([]byte{0x19, 0x01}, domain, message), nil
}

// x402Sign renders the 65-byte r||s||v Ethereum signature (v=27/28) as 0x hex.
func x402Sign(key *secp256k1.PrivateKey, digest []byte) string {
	compact := ecdsa.SignCompact(key, digest, false)
	sig := make([]byte, 65)
	copy(sig[0:32], compact[1:33])
	copy(sig[32:64], compact[33:65])
	sig[64] = compact[0] // 27 or 28 for uncompressed signing
	return "0x" + hex.EncodeToString(sig)
}

// x402PaymentHeader builds the base64 PAYMENT-SIGNATURE payload for a
// challenge, signed by key, at time now.
func x402PaymentHeader(key *secp256k1.PrivateKey, c *x402Challenge, now time.Time) (string, error) {
	from := x402KeyAddress(key)
	validAfter := now.Unix() - 60
	validBefore := now.Unix() + c.timeoutSecs
	digest, err := x402Digest(key, c, validAfter, validBefore)
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"x402Version": 2,
		"accepted":    c.accepted,
		"payload": map[string]any{
			"signature": x402Sign(key, digest),
			"authorization": map[string]any{
				"from":        from,
				"to":          x402ChecksumAddress(mustAddress(c.payTo)),
				"value":       c.amountAtomic,
				"validAfter":  strconv.FormatInt(validAfter, 10),
				"validBefore": strconv.FormatInt(validBefore, 10),
				"nonce":       c.nonce,
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

func mustAddress(s string) []byte {
	b, _ := x402AddressBytes(s)
	return b
}

// x402TopupChallenge posts the top-up without a payment header and returns the
// 402 challenge document.
func x402TopupChallenge(api billingAPI, amount string) (map[string]any, error) {
	_, err := api.Topup(amount, "x402", "", "")
	if err == nil {
		return nil, errors.New("x402: the server accepted the top-up without a 402 challenge")
	}
	var be *billingError
	if !errors.As(err, &be) {
		return nil, err
	}
	if be.Status != http.StatusPaymentRequired {
		return nil, err
	}
	if be.Extra == nil {
		return nil, errors.New("the server's 402 response had no body")
	}
	return be.Extra, nil
}

// runTopupX402 performs the three-step x402 top-up.
func runTopupX402(api billingAPI, req topupRequest) error {
	key, source, err := x402ResolveKey(req.x402Key)
	if err != nil {
		return err
	}
	_ = source // only used for the error message above
	doc, err := x402TopupChallenge(api, req.amount)
	if err != nil {
		return err
	}
	c, err := parseX402Challenge(doc)
	if err != nil {
		return err
	}
	header, err := x402PaymentHeader(key, c, time.Now())
	if err != nil {
		return err
	}
	resp, err := api.Topup(req.amount, "x402", "", header)
	if err != nil {
		return err
	}
	out := withAmount(resp, req.amount)
	if req.json {
		emitJSON(out)
		return nil
	}
	printTopupX402(out)
	return nil
}

// printTopupX402 renders the settled top-up.
func printTopupX402(resp map[string]any) {
	fmt.Println("Top-up settled with USDC on Base (x402).")
	fmt.Println()
	fmt.Printf("  Amount:       $%s\n", moneyLabel(topupField(resp, "amount_usd")))
	if bal := topupField(resp, "balance_usd"); bal != "—" {
		fmt.Printf("  Balance:      $%s\n", moneyLabel(bal))
	}
	if tx := topupField(resp, "transaction"); tx != "—" {
		fmt.Printf("  Transaction:  %s\n", tx)
	}
	if net := topupField(resp, "network"); net != "—" {
		fmt.Printf("  Network:      %s\n", x402NetworkLabel(net))
	}
	fmt.Println()
	fmt.Println("The payment was signed with your wallet key and settled on chain; the funds are ready to use.")
}

// x402NetworkLabel names a CAIP-2 network in plain words where known.
func x402NetworkLabel(network string) string {
	switch network {
	case "eip155:8453":
		return "Base (eip155:8453)"
	case "eip155:84532":
		return "Base Sepolia (eip155:84532)"
	}
	return network
}

func x402Int(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), t == float64(int64(t))
	case int:
		return int64(t), true
	case int64:
		return t, true
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(t, 10, 64)
		return n, err == nil
	}
	return 0, false
}

func x402Int64(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n, err == nil
}
