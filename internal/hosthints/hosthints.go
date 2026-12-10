// Package hosthints switches the SDK's use of the host hints the Tessera
// indexer publishes with its host list. With hints on, the SDK picks hosts for
// reads and writes using those hints, after each host's recent failure rate;
// hosts without a hint fall back to the SDK's stock comparison (measured
// throughput). With hints off the SDK is used exactly as it ships.
package hosthints

import (
	"strings"

	client "go.sia.tech/indexd/client/v2"
	"go.sia.tech/siastorage"
)

// EnvVar overrides the saved setting for one process. It accepts on/off,
// 1/0, true/false and yes/no; any other value is ignored.
const EnvVar = "TESSERA_HOST_HINTS"

// Parse reads an on/off value. ok is false when s is not a recognised value.
func Parse(s string) (on, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "1", "true", "yes":
		return true, true
	case "off", "0", "false", "no":
		return false, true
	}
	return false, false
}

// Enabled reports whether host hints are used. disabled is the saved setting
// (config.json "host_hints_disabled", default false, so hints are on); a
// recognised EnvVar value wins over it.
func Enabled(disabled bool, getenv func(string) string) bool {
	if getenv != nil {
		if on, ok := Parse(getenv(EnvVar)); ok {
			return on
		}
	}
	return !disabled
}

// Wrap returns the host-client decorator that applies the setting. It only
// sets the provider's switches; the client itself is returned unchanged.
func Wrap(enabled bool) func(siastorage.HostClient) siastorage.HostClient {
	return func(hc siastorage.HostClient) siastorage.HostClient {
		if c, ok := hc.(*client.Client); ok {
			p := c.Provider()
			p.Q1, p.Q2 = enabled, enabled
		}
		return hc
	}
}

// Options returns the SDK options for the setting. With hints off it returns
// nil, so the SDK is built exactly as it would be without this package.
func Options(enabled bool) []siastorage.Option {
	if !enabled {
		return nil
	}
	return []siastorage.Option{siastorage.WithHostClient(Wrap(true))}
}
