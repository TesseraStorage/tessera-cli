package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/slabs"
)

func TestParseShareArgs(t *testing.T) {
	// Defaults: create with a 24h TTL, multi-use, human output.
	req, err := parseShareArgs([]string{"docs/report.pdf"})
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if req.path != "docs/report.pdf" || req.ttl != 24*time.Hour || req.singleUse || req.list || req.revoke != "" || req.json {
		t.Errorf("default request: %+v", req)
	}

	// Flags with values do not leak into the path, in either --flag value or
	// --flag=value form.
	for _, args := range [][]string{
		{"a.txt", "--ttl", "30m", "--single-use", "--json"},
		{"--ttl=30m", "--single-use", "--json", "a.txt"},
	} {
		req, err := parseShareArgs(args)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if req.path != "a.txt" || req.ttl != 30*time.Minute || !req.singleUse || !req.json {
			t.Errorf("%v: got %+v", args, req)
		}
	}

	// A path that looks like an id is not consumed by --revoke.
	req, err = parseShareArgs([]string{"--revoke", "abc123"})
	if err != nil || req.revoke != "abc123" || req.path != "" {
		t.Errorf("--revoke: %+v %v", req, err)
	}
	req, err = parseShareArgs([]string{"--revoke=abc123", "--json"})
	if err != nil || req.revoke != "abc123" || !req.json {
		t.Errorf("--revoke=: %+v %v", req, err)
	}
	req, err = parseShareArgs([]string{"--list"})
	if err != nil || !req.list {
		t.Errorf("--list: %+v %v", req, err)
	}

	// Rejections.
	bad := []struct {
		args []string
		want string
	}{
		{[]string{}, "usage: share <path>"},
		{[]string{"a.txt", "--ttl", "nope"}, "not a positive duration"},
		{[]string{"a.txt", "--ttl", "0s"}, "not a positive duration"},
		{[]string{"a.txt", "--ttl", "-1h"}, "not a positive duration"},
		{[]string{"a.txt", "--ttl", "721h"}, "too long"},
		{[]string{"--ttl"}, "not a positive duration"}, // --ttl with no value: path also missing -> usage
		{[]string{"--list", "--revoke", "abc"}, "cannot be combined"},
		{[]string{"--revoke"}, "requires a link id"},
		{[]string{"--list", "--single-use"}, "--single-use applies to a new link only"},
		{[]string{"--revoke", "abc", "--single-use"}, "--single-use applies to a new link only"},
		{[]string{"--list", "a.txt"}, "takes no path"},
		{[]string{"--revoke", "abc", "a.txt"}, "takes no path"},
	}
	for _, c := range bad {
		if _, err := parseShareArgs(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: want error containing %q, got %v", c.args, c.want, err)
		}
	}

	// 30 days exactly is allowed; nothing above it is.
	if _, err := parseShareArgs([]string{"a.txt", "--ttl", "720h"}); err != nil {
		t.Errorf("720h: %v", err)
	}
}

func TestShareLinkState(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)
	consumed := now.Add(-time.Minute)
	revoked := now.Add(-2 * time.Minute)

	cases := []struct {
		name string
		link slabs.ShareLink
		want string
	}{
		{"active", slabs.ShareLink{ExpiresAt: future}, "active"},
		{"expired", slabs.ShareLink{ExpiresAt: past}, "expired"},
		{"expires exactly now", slabs.ShareLink{ExpiresAt: now}, "expired"},
		{"consumed", slabs.ShareLink{ExpiresAt: future, ConsumedAt: &consumed}, "consumed"},
		{"revoked", slabs.ShareLink{ExpiresAt: future, RevokedAt: &revoked}, "revoked"},
		{"revoked after consumed", slabs.ShareLink{ExpiresAt: future, ConsumedAt: &consumed, RevokedAt: &revoked}, "revoked"},
		{"expired earlier but consumed", slabs.ShareLink{ExpiresAt: past, ConsumedAt: &consumed}, "consumed"},
	}
	for _, c := range cases {
		if got := shareLinkState(c.link, now); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestShareLinkViewJSON(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	link := slabs.ShareLink{
		ID:        "0123456789abcdef0123456789abcdef",
		ObjectKey: types.Hash256{1, 2, 3},
		SingleUse: true,
		ExpiresAt: now.Add(time.Hour),
		CreatedAt: now,
	}
	var data map[string]any
	out := captureStdout(t, func() { emitJSON(shareLinkViewOf(link, now)) })
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	for _, key := range []string{"id", "object_key", "single_use", "state", "expires_at", "created_at"} {
		if _, ok := data[key]; !ok {
			t.Errorf("missing key %q in %s", key, out)
		}
	}
	if data["state"] != "active" || data["single_use"] != true {
		t.Errorf("view: %s", out)
	}
	if _, ok := data["consumed_at"]; ok {
		t.Errorf("consumed_at should be omitted when unset: %s", out)
	}
	// The API-facing shape uses camelCase keys; the CLI's --json output is
	// snake_case so the two are not confused.
	if !strings.Contains(out, `"single_use": true`) {
		t.Errorf("snake_case single_use missing: %s", out)
	}
}

func TestShareCreatedJSONKeys(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var data map[string]any
	out := captureStdout(t, func() {
		emitJSON(shareCreated{
			ID:        "id",
			URL:       "https://index.tessera.storage/objects/ab/shared?sl=id#encryption_key=k",
			Path:      "a.txt",
			ObjectKey: strings.Repeat("ab", 32),
			SHA256:    "deadbeef",
			Size:      16,
			SingleUse: false,
			ExpiresAt: now,
			CreatedAt: now,
		})
	})
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	for _, key := range []string{"id", "url", "path", "object_key", "sha256", "size", "single_use", "expires_at", "created_at"} {
		if _, ok := data[key]; !ok {
			t.Errorf("missing key %q", key)
		}
	}
}
