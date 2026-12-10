package main

import (
	"strings"
	"testing"
)

func TestFreshConfigKeepsHostHints(t *testing.T) {
	if !freshConfig(&Config{HostHintsDisabled: true}).HostHintsDisabled {
		t.Fatal("login must keep host_hints_disabled from the previous config")
	}
	if freshConfig(nil).HostHintsDisabled {
		t.Fatal("host hints must default to on")
	}
}

func TestDescribeHostHints(t *testing.T) {
	none := func(string) string { return "" }
	off := func(k string) string {
		if k == "TESSERA_HOST_HINTS" {
			return "off"
		}
		return ""
	}
	if got := describeHostHints(false, none); !strings.HasPrefix(got, "on") {
		t.Fatalf("default: %q", got)
	}
	if got := describeHostHints(true, none); got != "off" {
		t.Fatalf("saved off: %q", got)
	}
	if got := describeHostHints(false, off); !strings.Contains(got, "TESSERA_HOST_HINTS=off overrides it: off") {
		t.Fatalf("env override: %q", got)
	}
}
