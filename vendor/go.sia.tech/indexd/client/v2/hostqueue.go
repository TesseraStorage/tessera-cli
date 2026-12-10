package client

import (
	"cmp"
	"iter"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/chain"
	"go.sia.tech/indexd/hosts"
)

const (
	emaAlpha = 0.2

	failureRateHalfLife = time.Minute

	failureRateZeroThreshold = 0.01

	settingsPayloadSize = 270

	defaultReadThroughput = 1 << 20

	defaultWriteThroughput = (1 << 22) / 5

	minThroughputSampleBytes = 1 << 16
)

type rpcAverage struct {
	value float64
	init  bool
}

type Store interface {
	UsableHosts() ([]hosts.HostInfo, error)
	Addresses(types.PublicKey) ([]chain.NetAddress, error)
	Usable(types.PublicKey) (bool, error)
}

func (ra *rpcAverage) AddSample(v float64) {
	if !ra.init {
		ra.value = v
		ra.init = true
	} else {
		ra.value = emaAlpha*v + (1.0-emaAlpha)*ra.value
	}
}

func (ra *rpcAverage) Value() (float64, bool) {
	return ra.value, ra.init
}

type failureRate struct {
	value     float64
	init      bool
	lastDecay time.Time
}

func (fr *failureRate) AddSample(success bool) {
	sample := 1.0
	if success {
		sample = 0.0
	}
	if !fr.init {
		fr.value = sample
		fr.init = true
		fr.lastDecay = time.Now()
		return
	}
	fr.decay()
	fr.value = emaAlpha*sample + (1.0-emaAlpha)*fr.value
}

func (fr *failureRate) Value() float64 {
	fr.decay()
	if fr.value < failureRateZeroThreshold {
		return 0
	}
	return fr.value
}

func (fr *failureRate) decay() {
	if !fr.init {
		return
	}
	halfLives := int(time.Since(fr.lastDecay) / failureRateHalfLife)
	fr.value = math.Ldexp(fr.value, -halfLives)
	fr.lastDecay = fr.lastDecay.Add(time.Duration(halfLives) * failureRateHalfLife)
}

type hostMetric struct {
	rpcWriteAverage rpcAverage
	rpcReadAverage  rpcAverage
	rpcFailRate     failureRate

	inflightReads  atomic.Int64
	inflightWrites atomic.Int64
}

func (hm *hostMetric) combinedThroughput() (float64, bool) {
	r, rok := hm.rpcReadAverage.Value()
	w, wok := hm.rpcWriteAverage.Value()
	switch {
	case rok && wok:
		return (r + w) / 2, true
	case rok:
		return r, true
	case wok:
		return w, true
	default:
		return 0, false
	}
}

func (hm *hostMetric) inflight() int64 {
	return hm.inflightReads.Load() + hm.inflightWrites.Load()
}

type HostQueue struct {
	mu       sync.Mutex
	hosts    []types.PublicKey
	attempts map[types.PublicKey]int
}

func (q *HostQueue) Available() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.hosts)
}

func (q *HostQueue) Iter() iter.Seq2[types.PublicKey, int] {
	return func(yield func(types.PublicKey, int) bool) {
		for {
			host, attempts, ok := q.Next()
			if !ok || !yield(host, attempts) {
				return
			}
		}
	}
}

func (q *HostQueue) Next() (types.PublicKey, int, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.hosts) == 0 {
		return types.PublicKey{}, 0, false
	}
	host := q.hosts[0]
	q.hosts = q.hosts[1:]
	return host, q.attempts[host] + 1, true
}

func (q *HostQueue) Retry(host types.PublicKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.hosts = append(q.hosts, host)
	q.attempts[host]++
}

func NewHostQueue(hosts []types.PublicKey) *HostQueue {
	seen := make(map[types.PublicKey]struct{})
	uniqueHosts := make([]types.PublicKey, 0, len(hosts))
	for _, host := range hosts {
		if _, ok := seen[host]; !ok {
			seen[host] = struct{}{}
			uniqueHosts = append(uniqueHosts, host)
		}
	}
	return &HostQueue{
		hosts:    uniqueHosts,
		attempts: make(map[types.PublicKey]int),
	}
}

type Provider struct {
	store Store

	mu      sync.Mutex
	metrics map[types.PublicKey]*hostMetric
	m1      map[types.PublicKey]*int
	m2      map[types.PublicKey]*int

	globalReadThroughput  rpcAverage
	globalWriteThroughput rpcAverage

	Q1 bool
	Q2 bool
}

func (p *Provider) sortHosts(hosts []types.PublicKey, write bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sort.SliceStable(hosts, func(i, j int) bool {
		return p.cmpMetrics(hosts[i], hosts[j], write) < 0
	})
}

func (p *Provider) cmpMetrics(a, b types.PublicKey, write bool) int {
	am, aok := p.metrics[a]
	bm, bok := p.metrics[b]

	var m map[types.PublicKey]*int
	on := false
	if write {
		m, on = p.m2, p.Q2
	} else {
		m, on = p.m1, p.Q1
	}
	if on {
		var af, bf float64
		if aok {
			af = am.rpcFailRate.Value()
		}
		if bok {
			bf = bm.rpcFailRate.Value()
		}
		if c := cmp.Compare(af, bf); c != 0 {
			return c
		}
		if c := cn(m[a], m[b]); c != 0 {
			return c
		}

	}

	if !aok && !bok {
		return 0
	} else if !aok {
		return -1
	} else if !bok {
		return 1
	}
	if c := cmp.Compare(am.rpcFailRate.Value(), bm.rpcFailRate.Value()); c != 0 {
		return c
	}

	at, asampled := am.combinedThroughput()
	bt, bsampled := bm.combinedThroughput()
	if !asampled && !bsampled {
		return cmp.Compare(am.inflight(), bm.inflight())
	} else if !asampled {
		return -1
	} else if !bsampled {
		return 1
	}
	aw := at / float64(am.inflight()+1)
	bw := bt / float64(bm.inflight()+1)
	return cmp.Compare(bw, aw)
}

func cn(a, b *int) int {
	if a == nil && b == nil {
		return 0
	} else if a == nil {
		return 1
	} else if b == nil {
		return -1
	}
	return cmp.Compare(*a, *b)
}

func (p *Provider) metric(hostKey types.PublicKey) *hostMetric {
	m, ok := p.metrics[hostKey]
	if !ok {
		m = &hostMetric{}
		p.metrics[hostKey] = m
	}
	return m
}

func (p *Provider) AddReadSample(hostKey types.PublicKey, bytes uint64, elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	metric := p.metric(hostKey)
	if elapsed > 0 {
		throughput := float64(bytes) / elapsed.Seconds()
		metric.rpcReadAverage.AddSample(throughput)

		if bytes >= minThroughputSampleBytes {
			p.globalReadThroughput.AddSample(throughput)
		}
	}
	metric.rpcFailRate.AddSample(true)
}

func (p *Provider) ReadEstimate(bytes uint64) time.Duration {
	p.mu.Lock()
	rate, ok := p.globalReadThroughput.Value()
	p.mu.Unlock()
	if !ok || rate <= 0 {
		rate = defaultReadThroughput
	}
	return time.Duration(float64(bytes) / rate * float64(time.Second))
}

func (p *Provider) AddWriteSample(hostKey types.PublicKey, bytes uint64, elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	metric := p.metric(hostKey)
	if elapsed > 0 {
		throughput := float64(bytes) / elapsed.Seconds()
		metric.rpcWriteAverage.AddSample(throughput)

		if bytes >= minThroughputSampleBytes {
			p.globalWriteThroughput.AddSample(throughput)
		}
	}
	metric.rpcFailRate.AddSample(true)
}

func (p *Provider) WriteEstimate(bytes uint64) time.Duration {
	p.mu.Lock()
	rate, ok := p.globalWriteThroughput.Value()
	p.mu.Unlock()
	if !ok || rate <= 0 {
		rate = defaultWriteThroughput
	}
	return time.Duration(float64(bytes) / rate * float64(time.Second))
}

func (p *Provider) AddSettingsSample(hostKey types.PublicKey, latency time.Duration) {
	p.AddReadSample(hostKey, settingsPayloadSize, latency)
}

func (p *Provider) AddFailedRPC(hostKey types.PublicKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.metric(hostKey).rpcFailRate.AddSample(false)
}

func (p *Provider) AddTimedOutRPC(hostKey types.PublicKey, write bool, bytes uint64, elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	metric := p.metric(hostKey)
	metric.rpcFailRate.AddSample(false)
	if elapsed <= 0 {
		return
	}
	throughput := float64(bytes) / elapsed.Seconds()
	if write {
		metric.rpcWriteAverage.AddSample(throughput)
	} else {
		metric.rpcReadAverage.AddSample(throughput)
	}
}

func (p *Provider) TrackInflightRead(hostKey types.PublicKey) func() {
	p.mu.Lock()
	m := p.metric(hostKey)
	p.mu.Unlock()
	m.inflightReads.Add(1)
	return func() { m.inflightReads.Add(-1) }
}

func (p *Provider) TrackInflightWrite(hostKey types.PublicKey) func() {
	p.mu.Lock()
	m := p.metric(hostKey)
	p.mu.Unlock()
	m.inflightWrites.Add(1)
	return func() { m.inflightWrites.Add(-1) }
}

func (p *Provider) PickWrite(candidates []types.PublicKey) (host types.PublicKey, release func(), remaining []types.PublicKey, ok bool) {
	if len(candidates) == 0 {
		return types.PublicKey{}, nil, candidates, false
	}
	p.rm()
	p.mu.Lock()
	defer p.mu.Unlock()
	best := 0
	for i := 1; i < len(candidates); i++ {
		if p.cmpMetrics(candidates[i], candidates[best], true) < 0 {
			best = i
		}
	}
	picked := candidates[best]
	m := p.metric(picked)
	m.inflightWrites.Add(1)
	candidates[best] = candidates[len(candidates)-1]
	return picked, func() { m.inflightWrites.Add(-1) }, candidates[:len(candidates)-1], true
}

func (p *Provider) PickReads(candidates []types.PublicKey, n int) (picked []types.PublicKey, releases []func(), remaining []types.PublicKey) {
	sorted := candidates[:0]
	for _, host := range candidates {
		if u, err := p.store.Usable(host); err == nil && u {
			sorted = append(sorted, host)
		}
	}

	p.rm()
	p.mu.Lock()
	defer p.mu.Unlock()
	sort.SliceStable(sorted, func(i, j int) bool {
		return p.cmpMetrics(sorted[i], sorted[j], false) < 0
	})
	if len(sorted) < n {
		return nil, nil, sorted
	}

	releases = make([]func(), n)
	for i := range n {
		m := p.metric(sorted[i])
		m.inflightReads.Add(1)
		releases[i] = func() { m.inflightReads.Add(-1) }
	}
	return sorted[:n], releases, sorted[n:]
}

func (p *Provider) Addresses(hostKey types.PublicKey) ([]chain.NetAddress, error) {
	return p.store.Addresses(hostKey)
}

func (p *Provider) HostQueue() (*HostQueue, error) {
	hosts, err := p.store.UsableHosts()
	if err != nil {
		return nil, err
	}
	p.sm(hosts)
	hostKeys := make([]types.PublicKey, 0, len(hosts))
	for _, host := range hosts {
		hostKeys = append(hostKeys, host.PublicKey)
	}
	p.sortHosts(hostKeys, false)
	return &HostQueue{
		hosts:    hostKeys,
		attempts: make(map[types.PublicKey]int),
	}, nil
}

func (p *Provider) UploadQueue() (*HostQueue, error) {
	hosts, err := p.store.UsableHosts()
	if err != nil {
		return nil, err
	}
	p.sm(hosts)
	hostKeys := make([]types.PublicKey, 0, len(hosts))
	for _, host := range hosts {
		if host.GoodForUpload {
			hostKeys = append(hostKeys, host.PublicKey)
		}
	}
	p.sortHosts(hostKeys, true)
	return &HostQueue{
		hosts:    hostKeys,
		attempts: make(map[types.PublicKey]int),
	}, nil
}

func (p *Provider) Prioritize(hosts []types.PublicKey) []types.PublicKey {
	filtered := hosts[:0]
	for _, host := range hosts {
		if ok, err := p.store.Usable(host); err != nil || !ok {
			continue
		}
		filtered = append(filtered, host)
	}

	if p.on() {
		if infos, err := p.store.UsableHosts(); err == nil {
			p.sm(infos)
		}
	}

	p.sortHosts(filtered, false)

	return filtered
}

func (p *Provider) on() bool {
	return p.Q1 || p.Q2
}

func (p *Provider) sm(infos []hosts.HostInfo) {
	if !p.on() {
		return
	}
	a, b := mf(infos)
	p.mu.Lock()
	p.m1, p.m2 = a, b
	p.mu.Unlock()
}

func (p *Provider) rm() {
	if !p.on() {
		return
	}
	p.mu.Lock()
	have := p.m1 != nil || p.m2 != nil
	p.mu.Unlock()
	if have {
		return
	}
	if infos, err := p.store.UsableHosts(); err == nil {
		p.sm(infos)
	}
}

func mf(infos []hosts.HostInfo) (a, b map[types.PublicKey]*int) {
	a = make(map[types.PublicKey]*int, len(infos))
	b = make(map[types.PublicKey]*int, len(infos))
	for _, h := range infos {
		a[h.PublicKey] = h.R1
		b[h.PublicKey] = h.R2
	}
	return a, b
}

func (p *Provider) UsableHosts() ([]hosts.HostInfo, error) {
	return p.store.UsableHosts()
}

func NewProvider(store Store) *Provider {
	return &Provider{
		store:   store,
		metrics: make(map[types.PublicKey]*hostMetric),
	}
}
