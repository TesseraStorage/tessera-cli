package hosthints

import (
	"testing"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/chain"
	client "go.sia.tech/indexd/client/v2"
	"go.sia.tech/indexd/hosts"
	"go.uber.org/zap"
)

type store struct{ infos []hosts.HostInfo }

func (s *store) UsableHosts() ([]hosts.HostInfo, error)                { return s.infos, nil }
func (s *store) Addresses(types.PublicKey) ([]chain.NetAddress, error) { return nil, nil }
func (s *store) Usable(pk types.PublicKey) (bool, error) {
	for _, h := range s.infos {
		if h.PublicKey == pk {
			return true, nil
		}
	}
	return false, nil
}

func ptr(v int) *int { return &v }

// fleet returns five hosts. Measured throughput rises with the key byte, so
// the stock comparison puts host 5 first; the indexer's read hints (R1) and
// write hints (R2) prefer host 2, then 4, 1, 3, with host 5 carrying none.
func fleet(withHints bool) []hosts.HostInfo {
	r1 := []*int{ptr(3), ptr(1), ptr(4), ptr(2), nil}
	r2 := []*int{ptr(3), ptr(1), ptr(4), ptr(2), nil}
	var infos []hosts.HostInfo
	for i := range r1 {
		h := hosts.HostInfo{PublicKey: types.PublicKey{byte(i + 1)}, GoodForUpload: true}
		if withHints {
			h.R1, h.R2 = r1[i], r2[i]
		}
		infos = append(infos, h)
	}
	return infos
}

func sample(p *client.Provider, infos []hosts.HostInfo) {
	for i, h := range infos {
		for n := 0; n < 5; n++ {
			p.AddReadSample(h.PublicKey, uint64(1<<20)*uint64(i+1), time.Second)
			p.AddWriteSample(h.PublicKey, uint64(1<<20)*uint64(i+1), time.Second)
		}
	}
}

// queues builds a provider the way the SDK does, applies Wrap(enabled) when
// wrap is true, and returns the read and upload queues.
func queues(t *testing.T, infos []hosts.HostInfo, wrap, enabled bool) (read, write []types.PublicKey) {
	t.Helper()
	p := client.NewProvider(&store{infos})
	c := client.New(p, zap.NewNop())
	if wrap {
		if got := Wrap(enabled)(c); got != c {
			t.Fatal("Wrap must return the client unchanged")
		}
	}
	sample(p, infos)
	rq, err := p.HostQueue()
	if err != nil {
		t.Fatal(err)
	}
	uq, err := p.UploadQueue()
	if err != nil {
		t.Fatal(err)
	}
	return hostsOf(rq), hostsOf(uq)
}

func hostsOf(q *client.HostQueue) []types.PublicKey {
	var out []types.PublicKey
	for h := range q.Iter() {
		out = append(out, h)
	}
	return out
}

func keys(b ...byte) []types.PublicKey {
	out := make([]types.PublicKey, len(b))
	for i, v := range b {
		out[i] = types.PublicKey{v}
	}
	return out
}

func equal(t *testing.T, what string, got, want []types.PublicKey) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d hosts, want %d (%v)", what, len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: position %d = %v, want %v\ngot  %v\nwant %v", what, i, got[i], want[i], got, want)
		}
	}
}

func TestOnUsesIndexerHints(t *testing.T) {
	read, write := queues(t, fleet(true), true, true)
	want := keys(2, 4, 1, 3, 5) // hinted hosts by hint, host 5 (no hint) last
	equal(t, "read", read, want)
	equal(t, "write", write, want)
}

func TestOffMatchesStock(t *testing.T) {
	stockR, stockW := queues(t, fleet(true), false, false)
	equal(t, "stock read", stockR, keys(5, 4, 3, 2, 1)) // by measured throughput
	equal(t, "stock write", stockW, keys(5, 4, 3, 2, 1))

	offR, offW := queues(t, fleet(true), true, false)
	equal(t, "off read", offR, stockR)
	equal(t, "off write", offW, stockW)

	if Options(false) != nil {
		t.Fatal("Options(false) must add nothing to the SDK")
	}
	if len(Options(true)) != 1 {
		t.Fatal("Options(true) must add one option")
	}
}

func TestOnWithoutHintsMatchesStock(t *testing.T) {
	stockR, stockW := queues(t, fleet(false), false, false)
	onR, onW := queues(t, fleet(false), true, true)
	equal(t, "read", onR, stockR)
	equal(t, "write", onW, stockW)
}

func TestEnabled(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == EnvVar {
				return v
			}
			return ""
		}
	}
	cases := []struct {
		disabled bool
		env      string
		want     bool
	}{
		{false, "", true},
		{true, "", false},
		{true, "on", true},
		{false, "off", false},
		{false, "0", false},
		{true, "YES", true},
		{true, "maybe", false},
		{false, "maybe", true},
	}
	for _, c := range cases {
		if got := Enabled(c.disabled, env(c.env)); got != c.want {
			t.Errorf("Enabled(disabled=%v, %s=%q) = %v, want %v", c.disabled, EnvVar, c.env, got, c.want)
		}
	}
	if !Enabled(false, nil) {
		t.Error("nil getenv must use the saved setting")
	}
}
