package sharing

import (
	"context"
	"errors"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/threadgroup"
	"go.sia.tech/indexd/slabs"
	"go.uber.org/zap"
)

type (
	Store interface {
		AddSharingKey(account proto.Account, req KeyRequest) (Key, error)
		SharingKey(publicKey types.PublicKey) (Key, error)
		SharingKeys(account proto.Account, offset, limit int) ([]Key, error)
		DeleteSharingKey(account proto.Account, publicKey types.PublicKey) error
		AddSharedObject(account proto.Account, sharingKey types.PublicKey, req SharedObjectRequest) error
		DeleteSharedObject(account proto.Account, sharingKey types.PublicKey, objectKey types.Hash256) error
		PruneExpiredSharingKeys(cutoff time.Time) error

		SharedObjects(sharingKey types.PublicKey, offset, limit int) ([]slabs.SealedObject, error)
		SharingKeyObject(sharingKey types.PublicKey, objectKey types.Hash256) (slabs.SealedObject, error)
		SharingAccountKey(sharingKey types.PublicKey) (types.PrivateKey, error)
	}

	Manager struct {
		store Store

		tg  *threadgroup.ThreadGroup
		log *zap.Logger
	}
)

const pruneInterval = 10 * time.Minute

type Option func(*Manager)

func WithLogger(l *zap.Logger) Option {
	return func(m *Manager) {
		m.log = l
	}
}

func (m *Manager) maintenanceLoop(ctx context.Context) {
	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
		if err := m.store.PruneExpiredSharingKeys(time.Now()); err != nil && !(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			m.log.Error("maintenance failed", zap.String("task", "prune expired sharing keys"), zap.Error(err))
		}
	}
}

func (m *Manager) Close() error {
	m.tg.Stop()
	return nil
}

func (m *Manager) AddSharingKey(account proto.Account, req KeyRequest) (Key, error) {
	if err := req.validate(); err != nil {
		return Key{}, err
	} else if err := req.VerifySignature(); err != nil {
		return Key{}, err
	}
	return m.store.AddSharingKey(account, req)
}

func (m *Manager) SharingKey(publicKey types.PublicKey) (Key, error) {
	return m.store.SharingKey(publicKey)
}

func (m *Manager) OwnedSharingKey(account proto.Account, publicKey types.PublicKey) (Key, error) {
	key, err := m.SharingKey(publicKey)
	if err != nil {
		return Key{}, err
	} else if key.Account != types.PublicKey(account) {
		return Key{}, ErrSharingKeyNotFound
	}
	return key, nil
}

func (m *Manager) SharingKeys(account proto.Account, offset, limit int) ([]Key, error) {
	return m.store.SharingKeys(account, offset, limit)
}

func (m *Manager) DeleteSharingKey(account proto.Account, publicKey types.PublicKey) error {
	return m.store.DeleteSharingKey(account, publicKey)
}

func (m *Manager) AddSharedObject(account proto.Account, sharingKey types.PublicKey, req SharedObjectRequest) error {
	if err := req.validate(); err != nil {
		return err
	} else if err := req.VerifySignatures(sharingKey); err != nil {
		return err
	}
	return m.store.AddSharedObject(account, sharingKey, req)
}

func (m *Manager) DeleteSharedObject(account proto.Account, sharingKey types.PublicKey, objectKey types.Hash256) error {
	return m.store.DeleteSharedObject(account, sharingKey, objectKey)
}

func (m *Manager) OwnedSharedObjects(account proto.Account, sharingKey types.PublicKey, offset, limit int) ([]slabs.SealedObject, error) {
	if _, err := m.OwnedSharingKey(account, sharingKey); err != nil {
		return nil, err
	}
	return m.store.SharedObjects(sharingKey, offset, limit)
}

func (m *Manager) SharedObjects(sharingKey types.PublicKey, offset, limit int) ([]slabs.SealedObject, error) {
	return m.store.SharedObjects(sharingKey, offset, limit)
}

func (m *Manager) SharedObject(sharingKey types.PublicKey, objectKey types.Hash256) (slabs.SealedObject, error) {
	return m.store.SharingKeyObject(sharingKey, objectKey)
}

func (m *Manager) AccountTokens(sharingKey types.PublicKey, hostKeys []types.PublicKey) ([]proto.AccountToken, error) {
	key, err := m.store.SharingAccountKey(sharingKey)
	if err != nil {
		return nil, err
	}
	tokens := make([]proto.AccountToken, len(hostKeys))
	for i, hostKey := range hostKeys {
		tokens[i] = proto.NewAccountToken(key, hostKey)
	}
	return tokens, nil
}

func NewManager(store Store, opts ...Option) (*Manager, error) {
	m := &Manager{
		store: store,
		tg:    threadgroup.New(),
		log:   zap.NewNop(),
	}
	for _, opt := range opts {
		opt(m)
	}

	ctx, cancel, err := m.tg.AddContext(context.Background())
	if err != nil {
		return nil, err
	}

	go func() {
		defer cancel()
		m.maintenanceLoop(ctx)
	}()

	return m, nil
}
