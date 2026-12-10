package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/chain"
	"go.sia.tech/coreutils/rhp/v4"
	"go.sia.tech/coreutils/rhp/v4/siamux"
	"go.sia.tech/coreutils/threadgroup"
	"go.sia.tech/mux/v3"
	"go.uber.org/zap"
)

const defaultConnectTimeout = 10 * time.Second

type transport struct {
	connectTimeout time.Duration

	mu      sync.Mutex
	dialCh  chan struct{}
	tc      rhp.TransportClient
	release context.CancelFunc
}

var dialSiamux = siamux.Dial

func (t *transport) close() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.tc != nil {
		t.tc.Close()
	}
	t.tc = nil
	if t.release != nil {
		t.release()
		t.release = nil
	}
}

func (t *transport) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.tc != nil {
		t.tc.Close()
		t.tc = nil
	}
	if t.release != nil {
		t.release()
		t.release = nil
	}
}

type dialCancelGuard struct {
	cancel context.CancelFunc

	mu        sync.Mutex
	sealed    bool
	cancelled bool
}

func (g *dialCancelGuard) abort() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sealed {
		return
	}
	g.cancelled = true
	g.cancel()
}

func (g *dialCancelGuard) seal() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sealed = true
	return g.cancelled
}

func (t *transport) dial(ctx context.Context, hostKey types.PublicKey, addresses []chain.NetAddress) (rhp.TransportClient, error) {
	t.mu.Lock()
	if t.tc != nil {

		defer t.mu.Unlock()
		return t.tc, nil
	}

	dialCh := t.dialCh
	for dialCh != nil {

		t.mu.Unlock()

		select {
		case <-dialCh:

			t.mu.Lock()
			if t.tc != nil {
				tc := t.tc
				t.mu.Unlock()
				return tc, nil
			}
			dialCh = t.dialCh
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	dialCh = make(chan struct{})
	defer func() {
		t.mu.Lock()
		t.dialCh = nil
		close(dialCh)
		t.mu.Unlock()
	}()
	t.dialCh = dialCh
	t.tc = nil
	t.mu.Unlock()

	var wg sync.WaitGroup
	sema := make(chan struct{}, 2)

	var dialCtx, dialCancel = context.WithTimeout(ctx, t.connectTimeout)
	defer dialCancel()

	connectErrs := make([]error, len(addresses))

top:
	for i, addr := range addresses {
		select {
		case <-dialCtx.Done():
			break top
		case sema <- struct{}{}:
		}
		wg.Add(1)
		go func(i int, addr chain.NetAddress) {
			defer func() {
				<-sema
				wg.Done()
			}()

			if addr.Protocol != siamux.Protocol {
				return
			}

			attemptCtx, attemptCancel := context.WithCancel(context.Background())
			guard := &dialCancelGuard{cancel: attemptCancel}
			stop := make(chan struct{})
			var stopOnce sync.Once
			stopAbort := func() { stopOnce.Do(func() { close(stop) }) }
			go func() {
				select {
				case <-dialCtx.Done():
					guard.abort()
				case <-stop:
				}
			}()

			transport, err := dialSiamux(attemptCtx, addr.Address, hostKey)

			cancelled := guard.seal()
			stopAbort()
			if err != nil || cancelled {
				if transport != nil {
					_ = transport.Close()
				}
				attemptCancel()
				if err == nil {
					err = context.Canceled
				}
				connectErrs[i] = err
				return
			}

			t.mu.Lock()
			if t.tc == nil {
				t.tc = transport
				t.release = attemptCancel
				t.mu.Unlock()

				dialCancel()
				return
			}
			t.mu.Unlock()
			_ = transport.Close()
			attemptCancel()
		}(i, addr)
	}

	wg.Wait()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tc == nil {
		return nil, fmt.Errorf("failed to connect to host %s (%w)", hostKey.String(), errors.Join(connectErrs...))
	}
	return t.tc, nil
}

type Client struct {
	log             *zap.Logger
	tg              *threadgroup.ThreadGroup
	hosts           *Provider
	heightTolerance uint64

	mu             sync.Mutex
	cachedSettings map[types.PublicKey]proto.HostSettings
	transports     map[types.PublicKey]*transport
}

func (c *Client) Provider() *Provider {
	return c.hosts
}

func (c *Client) resetTransport(hostKey types.PublicKey) {
	c.mu.Lock()
	t := c.transports[hostKey]
	if t != nil {
		t.reset()
	}
	c.mu.Unlock()
}

func (c *Client) hostTransport(ctx context.Context, hostKey types.PublicKey) (rhp.TransportClient, error) {
	addresses, err := c.hosts.Addresses(hostKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get host addresses: %w", err)
	} else if len(addresses) == 0 {
		return nil, errors.New("no addresses found for host")
	}

	c.mu.Lock()
	t := c.transports[hostKey]
	if t == nil {
		t = &transport{connectTimeout: defaultConnectTimeout}
		c.transports[hostKey] = t
	}
	c.mu.Unlock()
	return t.dial(ctx, hostKey, addresses)
}

func isFailedRPC(ctx context.Context, err error) bool {
	switch {
	case ctx.Err() != nil:
		return false
	case errors.Is(err, proto.ErrSectorNotFound), errors.Is(err, proto.ErrSectorCorrupt):
		return false
	default:
		return err != nil
	}
}

func (c *Client) rpcFn(ctx context.Context, hostKey types.PublicKey, fn func(ctx context.Context, transport rhp.TransportClient) error) (err error) {
	defer func() {

		if isFailedRPC(ctx, err) {
			c.hosts.AddFailedRPC(hostKey)
		}
	}()

	transport, err := c.hostTransport(ctx, hostKey)
	if err != nil {
		return fmt.Errorf("failed to get transport: %w", err)
	}

	err = fn(ctx, transport)
	if err == nil {
		return nil
	} else if shouldResetTransport(err) {
		c.log.Debug("resetting transport", zap.Stringer("host", hostKey), zap.Error(err))
		c.resetTransport(hostKey)
	}

	return err
}

func (c *Client) AddFailedRPC(hostKey types.PublicKey) {
	c.hosts.AddFailedRPC(hostKey)
}

func (c *Client) AddTimedOutRPC(hostKey types.PublicKey, write bool, bytes uint64, elapsed time.Duration) {
	c.hosts.AddTimedOutRPC(hostKey, write, bytes, elapsed)
}

func (c *Client) AccountBalance(ctx context.Context, hostKey types.PublicKey, accountKey proto.Account) (balance types.Currency, err error) {
	err = c.rpcFn(ctx, hostKey, func(ctx context.Context, transport rhp.TransportClient) error {
		balance, err = rhp.RPCAccountBalance(ctx, transport, accountKey)
		return err
	})
	return
}

func (c *Client) Prices(ctx context.Context, hostKey types.PublicKey) (prices proto.HostPrices, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return proto.HostPrices{}, err
	}
	defer done()

	var settings proto.HostSettings
	var cached bool
	start := time.Now()
	err = c.rpcFn(ctx, hostKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, cached, err = c.settings(ctx, hostKey, transport)
		return err
	})
	if err == nil && !cached {
		c.hosts.AddSettingsSample(hostKey, time.Since(start))
	}
	prices = settings.Prices
	return
}

func (c *Client) WriteSector(ctx context.Context, accountKey types.PrivateKey, hostKey types.PublicKey, data []byte) (result rhp.RPCWriteSectorResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCWriteSectorResult{}, err
	}
	defer done()

	start := time.Now()
	err = c.rpcFn(ctx, hostKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, _, err := c.settings(ctx, hostKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		token := proto.NewAccountToken(accountKey, hostKey)
		result, err = rhp.RPCWriteSector(ctx, transport, settings.Prices, token, bytes.NewReader(data), uint64(len(data)))
		return err
	})
	if err == nil {
		c.hosts.AddWriteSample(hostKey, uint64(len(data)), time.Since(start))
	}
	return
}

func (c *Client) ReadSector(ctx context.Context, accountKey types.PrivateKey, hostKey types.PublicKey, root types.Hash256, w io.Writer, offset, length uint64) (result rhp.RPCReadSectorResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCReadSectorResult{}, err
	}
	defer done()

	start := time.Now()
	err = c.rpcFn(ctx, hostKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, _, err := c.settings(ctx, hostKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		token := proto.NewAccountToken(accountKey, hostKey)
		result, err = rhp.RPCReadSector(ctx, transport, settings.Prices, token, w, root, offset, length)
		return err
	})
	if err == nil {
		c.hosts.AddReadSample(hostKey, length, time.Since(start))
	}
	return
}

func (c *Client) HostQueue() (*HostQueue, error) {
	return c.hosts.HostQueue()
}

func (c *Client) UploadQueue() (*HostQueue, error) {
	return c.hosts.UploadQueue()
}

func (c *Client) Prioritize(hosts []types.PublicKey) []types.PublicKey {
	return c.hosts.Prioritize(hosts)
}

func (c *Client) ReadEstimate(bytes uint64) time.Duration {
	return c.hosts.ReadEstimate(bytes)
}

func (c *Client) WriteEstimate(bytes uint64) time.Duration {
	return c.hosts.WriteEstimate(bytes)
}

func (c *Client) PickWrite(candidates []types.PublicKey) (host types.PublicKey, release func(), remaining []types.PublicKey, ok bool) {
	return c.hosts.PickWrite(candidates)
}

func (c *Client) PickReads(candidates []types.PublicKey, n int) (picked []types.PublicKey, releases []func(), remaining []types.PublicKey) {
	return c.hosts.PickReads(candidates, n)
}

func (c *Client) TrackInflightRead(hostKey types.PublicKey) func() {
	return c.hosts.TrackInflightRead(hostKey)
}

func (c *Client) TrackInflightWrite(hostKey types.PublicKey) func() {
	return c.hosts.TrackInflightWrite(hostKey)
}

func (c *Client) WarmConnections(ctx context.Context) error {

	his, err := c.hosts.UsableHosts()
	if err != nil {
		c.log.Error("failed to warm connections", zap.Error(err))
		return err
	}

	var hosts []types.PublicKey
	for _, hi := range his {
		if hi.GoodForUpload {
			hosts = append(hosts, hi.PublicKey)
		}
	}
	if len(hosts) == 0 {
		return nil
	}

	cancel, err := c.tg.Add()
	if err != nil {
		return err
	}
	defer cancel()

	var wg sync.WaitGroup
	var warmed atomic.Uint64
	sema := make(chan struct{}, 15)
	for _, hk := range hosts {
		select {
		case <-c.tg.Done():
			return nil
		case sema <- struct{}{}:
		}

		wg.Add(1)
		go func(hk types.PublicKey) {
			defer func() {
				<-sema
				wg.Done()
			}()

			pCtx, cancel := context.WithTimeout(ctx, time.Second)
			_, err := c.Prices(pCtx, hk)
			cancel()

			if err == nil {
				warmed.Add(1)
			}
		}(hk)
	}

	wg.Wait()

	c.log.Debug("warmed connections", zap.Uint64("warmed", warmed.Load()), zap.Int("total", len(hosts)))
	return nil
}

func (c *Client) Close() error {
	c.tg.Stop()

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, transport := range c.transports {
		transport.close()
	}
	return nil
}

var ErrPricesHeightDrift = errors.New("host prices tip height too far behind local tip height")

func (c *Client) checkPricesHeight(prices proto.HostPrices, localHeight uint64) error {
	if prices.TipHeight < localHeight && localHeight-prices.TipHeight > c.heightTolerance {
		return fmt.Errorf("%w: host height %d, local height %d, tolerance %d", ErrPricesHeightDrift, prices.TipHeight, localHeight, c.heightTolerance)
	}
	return nil
}

func (c *Client) refreshSettings(ctx context.Context, hostKey types.PublicKey, transport rhp.TransportClient) (proto.HostSettings, error) {
	settings, err := rhp.RPCSettings(ctx, transport)
	if err != nil {
		return proto.HostSettings{}, err
	} else if err := settings.Prices.Validate(hostKey); err != nil {
		return proto.HostSettings{}, fmt.Errorf("host returned invalid prices: %w", err)
	}

	c.mu.Lock()
	c.cachedSettings[hostKey] = settings
	c.mu.Unlock()
	return settings, nil
}

func (c *Client) settings(ctx context.Context, hostKey types.PublicKey, transport rhp.TransportClient) (proto.HostSettings, bool, error) {
	c.mu.Lock()
	settings, ok := c.cachedSettings[hostKey]
	c.mu.Unlock()

	if ok && time.Until(settings.Prices.ValidUntil) > 30*time.Second {
		return settings, true, nil
	}

	settings, err := c.refreshSettings(ctx, hostKey, transport)
	if err != nil {
		return proto.HostSettings{}, false, err
	}
	return settings, false, nil
}

func shouldResetTransport(err error) bool {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return false
	case errors.Is(err, mux.ErrClosedStream):

		return false
	case errors.Is(err, os.ErrDeadlineExceeded):

		return false
	default:
		return proto.ErrorCode(err) == proto.ErrorCodeTransport
	}
}

func New(hosts *Provider, log *zap.Logger) *Client {
	return &Client{
		heightTolerance: 36,
		log:             log,
		tg:              threadgroup.New(),
		hosts:           hosts,
		cachedSettings:  make(map[types.PublicKey]proto.HostSettings),
		transports:      make(map[types.PublicKey]*transport),
	}
}
