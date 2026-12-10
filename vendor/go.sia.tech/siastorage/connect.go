package siastorage

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/threadgroup"
	"go.sia.tech/coreutils/wallet"
	"go.sia.tech/indexd/api/appclient"
	"go.sia.tech/indexd/keys"
	"go.uber.org/zap"
	"lukechampine.com/frand"
)

var (
	ErrBuilderConsumed = errors.New("builder already consumed")

	ErrNoConnectionRequest = errors.New("no connection request")

	ErrRequestExpired = errors.New("connection request expired")

	ErrNotApproved = errors.New("connection not approved")

	ErrUnauthorized = errors.New("app key is not authorized")

	ErrUserRejected = appclient.ErrUserRejected
)

type (
	AppMetadata struct {
		ID          types.Hash256
		Name        string
		Description string
		LogoURL     string
		ServiceURL  string
		CallbackURL string
	}
)

type Builder struct {
	ephemeralKey types.PrivateKey
	client       *appclient.Client

	info         appclient.Info
	registerResp *appclient.RegisterAppResponse
	sharedSecret types.Hash256

	consumed *atomic.Bool

	mockApp       appClient
	mockHost      hostClient
	mockHostCache *hostCache
}

func (b *Builder) consume() error {
	if !b.consumed.CompareAndSwap(false, true) {
		return ErrBuilderConsumed
	}
	return nil
}

func (b *Builder) checkConsumed() error {
	if b.consumed.Load() {
		return ErrBuilderConsumed
	}
	return nil
}

func (b *Builder) WaitForApproval(ctx context.Context) error {
	if err := b.checkConsumed(); err != nil {
		return err
	}

	if b.registerResp == nil {
		return ErrNoConnectionRequest
	} else if time.Until(b.registerResp.Expiration) <= 0 {
		return ErrRequestExpired
	}

	ctx, cancel := context.WithDeadlineCause(ctx, b.registerResp.Expiration, ErrRequestExpired)
	defer cancel()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ticker.C:
			status, err := b.client.RequestStatus(ctx, b.ephemeralKey, b.registerResp.StatusURL)
			if errors.Is(err, ErrUserRejected) {
				return ErrUserRejected
			} else if err != nil {
				if cause := context.Cause(ctx); cause != nil {
					return cause
				}
				return fmt.Errorf("failed to check request status: %w", err)
			} else if status.Approved {
				b.sharedSecret = status.UserSecret
				return nil
			}
		}
	}
}

func (b *Builder) Register(ctx context.Context, mnemonic string) (*SDK, error) {
	if err := b.checkConsumed(); err != nil {
		return nil, err
	}

	if b.sharedSecret == (types.Hash256{}) {
		return nil, ErrNotApproved
	}

	appKey, err := deriveAppKey(mnemonic, b.info.AppID, b.sharedSecret)
	if err != nil {
		return nil, fmt.Errorf("failed to derive app key: %w", err)
	} else if err := b.client.RegisterApp(ctx, b.registerResp.RegisterURL, b.ephemeralKey, appKey); err != nil {
		return nil, fmt.Errorf("failed to register app key: %w", err)
	}

	b.registerResp = nil
	clear(b.sharedSecret[:])
	return b.SDK(appKey)
}

func (b *Builder) RequestConnection(ctx context.Context) (string, error) {
	if err := b.checkConsumed(); err != nil {
		return "", err
	}
	resp, err := b.client.RequestAppConnection(ctx, b.ephemeralKey, b.info)
	if err != nil {
		return "", fmt.Errorf("failed to request app connection: %w", err)
	}
	b.registerResp = &resp
	return resp.ResponseURL, nil
}

func (b *Builder) SDK(appKey types.PrivateKey, opts ...Option) (*SDK, error) {
	if err := b.checkConsumed(); err != nil {
		return nil, err
	}

	if b.mockApp != nil {
		if err := b.consume(); err != nil {
			return nil, err
		}
		sdk := &SDK{
			appKey:     appKey,
			app:        b.mockApp,
			hosts:      b.mockHost,
			hostsCache: b.mockHostCache,

			newHosts: func(*hostCache) hostClient { return b.mockHost },
			tg:       threadgroup.New(),
			log:      zap.NewNop(),
		}
		for _, opt := range opts {
			opt(sdk)
		}
		return sdk, nil
	}

	if ok, err := b.client.CheckAppAuth(context.Background(), appKey); err != nil {
		return nil, fmt.Errorf("failed to check app auth: %w", err)
	} else if !ok {
		return nil, ErrUnauthorized
	}
	sdk, err := initSDK(appKey, b.client, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize SDK: %w", err)
	}
	if err := b.consume(); err != nil {
		return nil, err
	}
	return sdk, nil
}

func deriveAppKey(mnemonic string, appID types.Hash256, sharedSecret types.Hash256) (types.PrivateKey, error) {
	var seed [32]byte
	if err := wallet.SeedFromPhrase(&seed, mnemonic); err != nil {
		return nil, fmt.Errorf("failed to derive seed from phrase: %w", err)
	}
	defer clear(seed[:])
	buf := keys.Derive(append(seed[:], sharedSecret[:]...), appID[:], []byte("indexd app key derivation"), 32)
	defer clear(buf)

	return types.NewPrivateKeyFromSeed(buf), nil
}

func NewBuilder(indexerURL string, metadata AppMetadata) *Builder {
	return &Builder{
		ephemeralKey: types.GeneratePrivateKey(),
		info: appclient.Info{
			AppID:       metadata.ID,
			Name:        metadata.Name,
			Description: metadata.Description,
			LogoURL:     metadata.LogoURL,
			ServiceURL:  metadata.ServiceURL,
			CallbackURL: metadata.CallbackURL,
		},
		client:   appclient.NewClient(indexerURL),
		consumed: &atomic.Bool{},
	}
}

func GenerateAppID() (id types.Hash256) {
	frand.Read(id[:])
	return id
}

func NewSeedPhrase() string {
	return wallet.NewSeedPhrase()
}
