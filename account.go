package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// cmdAccount shows the billing account dashboard.
//
//	tessera account [--json]
//
// GET /account is authenticated with whichever billing credential is stored: a
// human session when one exists, otherwise an agent key. The human table names
// the active credential but never prints either secret. period_end and
// days_left are null for zero-burn accounts (moneyd dunning.py:171-175) and
// render as an em dash. --json emits the server object unchanged plus a
// non-secret credential tag, so scripts can tell which identity answered.
func cmdAccount(args []string) {
	if pos := positional(args); len(pos) > 0 && pos[0] == "delete" {
		cmdAccountDelete(args[1:])
		return
	}
	if pos := positional(args); len(pos) > 0 && pos[0] == "purge-data" {
		cmdAccountPurgeData(args[1:])
		return
	}
	acct, credential, err := fetchAccountSummary()
	if err != nil {
		fatal("%s", describeBillingError(err))
	}
	if hasFlag(args, "--json") {
		emitJSON(accountWithCredential(acct, credential))
		return
	}
	printAccountTable(acct, credential)
}

// fetchAccountSummary loads the config, refuses to call the API without a
// billing credential, and fetches GET /account. It returns the tag of the
// credential authAuto used ("session" or "agent"). Split from cmdAccount so
// the guidance paths stay testable without os.Exit.
func fetchAccountSummary() (map[string]any, string, error) {
	cfg, err := loadConfig()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Cold start: no config file at all. Point at both ways to get a
			// billing credential.
			return nil, "", errNoBillingCredentials
		}
		return nil, "", fmt.Errorf("read config: %w", err)
	}
	credential := credentialLabel(cfg)
	if credential == "" {
		return nil, "", errNoBillingCredentials
	}
	acct, err := newBillingClient(cfg).Account()
	if err != nil {
		return nil, "", err
	}
	return acct, credential, nil
}

// credentialLabel names the stored credential authAuto selects: a saved human
// session wins over an agent key (billing.go), and "" means neither is stored.
func credentialLabel(cfg *Config) string {
	switch {
	case cfg.BillingSession != "":
		return "session"
	case cfg.BillingAgentKey != "":
		return "agent"
	default:
		return ""
	}
}

// credentialText is the human-readable form of a credentialLabel value.
func credentialText(credential string) string {
	if credential == "agent" {
		return "API key"
	}
	return credential
}

// accountWithCredential copies the server object and adds the credential tag
// for --json. Server fields pass through untouched (balance_usd stays a string,
// nulls stay null); the credential's value is never added.
func accountWithCredential(acct map[string]any, credential string) map[string]any {
	out := make(map[string]any, len(acct)+4)
	for k, v := range acct {
		out[k] = v
	}
	out["credential"] = credential
	if v := buildTrialView(acct); v != nil {
		out["trial"] = v
		// Trial: days_left:0 from burn/balance reads as "deleted now" while
		// text says N days keep-until. Force null and expose ISO keep-until.
		if v.FreeTrial && creditIsZero(v.CreditUSD) {
			out["days_left"] = nil
			if v.FileKeptUntil != "" {
				out["file_kept_until"] = v.FileKeptUntil
				out["trial_expires_at"] = v.FileKeptUntil
			}
			// Dedupe: drop overlapping trial_* keys from readiness copy so
			// agents read them from "trial" (TT run 5 #5). Keep state/message.
			if r, ok := out["readiness"].(map[string]any); ok {
				rc := make(map[string]any, len(r))
				for rk, rv := range r {
					switch rk {
					case "trial_ends_at", "trial_upload_used", "trial_download_used",
						"trial_credit_usd", "trial_credit_posted", "trial_credit_deprecated",
						"grace_ends_at", "free_trial", "can_upload", "top_up_required":
						continue
					}
					rc[rk] = rv
				}
				out["readiness"] = rc
			}
		}
	}
	if r, ok := out["readiness"]; ok {
		out["readiness"] = publicReadinessJSON(r, buildTrialView(acct))
	}
	honestEgressJSON(out, acct)
	if h, ok := optimizeHintFromAccount(acct); ok {
		out["optimize_hint"] = h
	}
	return out
}

// accountBalanceUSD renders balance_usd for the human tables. FastAPI sends a
// JSON number: it is formatted to exactly two decimals, so 7.5 renders as
// 7.50 and large balances never fall into scientific notation. A quoted
// decimal is a legacy/defensive shape and passes through as sent; missing and
// null fields render as "".
func accountBalanceUSD(acct map[string]any, key string) string {
	v, ok := acct[key]
	if !ok || v == nil {
		return ""
	}
	switch n := v.(type) {
	case float64:
		return strconv.FormatFloat(n, 'f', 2, 64)
	case int:
		return strconv.FormatFloat(float64(n), 'f', 2, 64)
	case int64:
		return strconv.FormatFloat(float64(n), 'f', 2, 64)
	case string:
		// moneyd serialises Decimal balances as strings ("0", "0.05"). Render
		// them exactly like numbers so the table and --json agree.
		if f, err := strconv.ParseFloat(n, 64); err == nil && (!strings.Contains(n, ".") || len(n)-strings.Index(n, ".")-1 <= 2) {
			return strconv.FormatFloat(f, 'f', 2, 64)
		}
		return n
	default:
		return fmt.Sprintf("%v", v)
	}
}

// displayUSD shortens an exact decimal string for people: more than four
// decimals round to four ("0.04989375392" -> "0.0499"), anything shorter is
// left alone. --json output keeps the exact value.
func displayUSD(s string) string {
	if s == "" {
		return s
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	neg := f < 0
	if neg {
		f = -f
	}
	var out string
	if f >= 1 {
		// v1.12.0: two decimals from $1 up.
		out = strconv.FormatFloat(f, 'f', 2, 64)
	} else {
		// v1.12.0: up to six decimals below $1 (one 40 MiB upload is
		// $0.000042), trailing zeros trimmed down to two.
		out = strconv.FormatFloat(f, 'f', 6, 64)
		for strings.HasSuffix(out, "0") && len(out)-strings.Index(out, ".")-1 > 2 {
			out = strings.TrimSuffix(out, "0")
		}
		if out == "0.00" && f > 0 {
			out = "<0.000001"
		}
	}
	if neg && out != "0.00" {
		out = "-" + out
	}
	return out
}

// signedMoney is the human balance: the sign sits before the dollar sign.
// displayUSD already carries the minus; this moves it in front of "$".
// $1 and up stay two decimals; below $1 up to six, trailing zeros trimmed to two.
func signedMoney(s string) string {
	d := displayUSD(s)
	if d == "" {
		return ""
	}
	if strings.HasPrefix(d, "-") {
		return "-$" + strings.TrimPrefix(d, "-")
	}
	return "$" + d
}

// printAccountTable renders the human dashboard. Missing and null fields render
// as an em dash rather than a Go formatting artifact.
func printAccountTable(acct map[string]any, credential string) {
	field := func(label, value string) {
		fmt.Printf("  %-14s %s\n", label+":", dashIfEmpty(value))
	}
	balance := signedMoney(accountBalanceUSD(acct, "balance_usd"))
	field("Billing ID", accountString(acct, "billing_id"))
	field("Status", accountString(acct, "status"))
	field("Balance", balance)
	if line := starterCreditLine(acct); line != "" {
		fmt.Printf("  %s\n", line)
	}
	field("Downloads", egressDisplay(acct))
	days := daysLeftField(acct)
	field("Days left", days)
	field("Credential", credentialText(credential))
	field("Top-up", accountString(acct, "topup_url"))
	if v := buildTrialView(acct); v != nil {
		field("Readiness", readinessLabel(v.State))
		fmt.Printf("  %-14s %s\n", "", v.Summary)
		if v.UploadsLine != "" && !strings.Contains(v.Summary, "blocked until you top up") {
			fmt.Printf("  %-14s %s\n", "", v.UploadsLine)
		}
	}
	if h, ok := optimizeHintFromAccount(acct); ok {
		field("Optimize", h.Message)
	}
	if _, sentence, ok := accountStanding(acct); ok {
		fmt.Println()
		fmt.Println(sentence)
	}
}

// accountStanding extracts the standing object moneyd's GET /account adds
// (Sonnet packet "standing-message", 2026-11-15): {"code", "sentence"}. ok
// is false when the field is absent (an older moneyd, additive-only
// backward compatibility) so callers never print a zero value.
func accountStanding(acct map[string]any) (code, sentence string, ok bool) {
	raw, exists := acct["standing"]
	if !exists || raw == nil {
		return "", "", false
	}
	m, isMap := raw.(map[string]any)
	if !isMap {
		return "", "", false
	}
	code, _ = m["code"].(string)
	sentence, _ = m["sentence"].(string)
	if sentence == "" {
		return "", "", false
	}
	return code, sentence, true
}

// standingCheck is a GET /account standing lookup started while a transfer is
// in flight. Running it concurrently keeps the post-transfer warning off the
// critical path; its answer is at most one transfer-duration stale.
type standingCheck struct {
	done     chan struct{}
	sentence string
}

// startStandingCheck starts the account standing lookup in the background. It
// is best-effort: a missing credential or fetch failure leaves it silent and
// never fails the transfer that already succeeded (Sonnet packet
// "standing-message", 2026-11-15). Call printIfNotGood after a successful
// upload/download/delete to wait for the result.
func startStandingCheck() *standingCheck {
	c := &standingCheck{done: make(chan struct{})}
	go func() {
		defer close(c.done)
		acct, _, err := fetchAccountSummary()
		if err != nil {
			return
		}
		code, sentence, ok := accountStanding(acct)
		if !ok || code == "good" {
			return
		}
		c.sentence = sentence
	}()
	return c
}

// printIfNotGood waits for the background standing lookup and prints the one
// sentence when standing is not "good". The lookup ran concurrently with the
// transfer, so this only adds wall time when the fetch outlasts the transfer.
// A successful transfer stays quiet when standing is good.
func (c *standingCheck) printIfNotGood() {
	if c == nil {
		return
	}
	<-c.done
	if c.sentence != "" {
		fmt.Println(c.sentence)
	}
}

// dashIfEmpty renders missing/null fields as an em dash.
func dashIfEmpty(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// accountBytes renders a byte-count field, or "" when it is absent.
func accountBytes(acct map[string]any, key string) string {
	n, ok := accountUint64(acct, key)
	if !ok {
		return ""
	}
	return formatBytes(n)
}

// accountDaysLeft renders days_left, which moneyd nulls when burn is zero.
func accountDaysLeft(acct map[string]any) string {
	if n, ok := accountUint64(acct, "days_left"); ok {
		return strconv.FormatUint(n, 10)
	}
	return ""
}

// accountUint64 extracts a non-negative integer field. JSON numbers decode as
// float64; quoted integers are accepted defensively (moneyd renders decimals
// such as balance_usd as strings).
func accountUint64(acct map[string]any, key string) (uint64, bool) {
	v, ok := acct[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case string:
		parsed, err := strconv.ParseUint(n, 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}
