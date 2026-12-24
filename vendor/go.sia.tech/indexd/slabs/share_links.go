package slabs

import (
	"context"
	"errors"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
)

var (
	ErrShareLinkNotFound = errors.New("share link not found")

	ErrShareLinkRevoked = errors.New("share link has been revoked")

	ErrShareLinkExpired = errors.New("share link has expired")

	ErrShareLinkConsumed = errors.New("share link has already been used")
)

type (
	ShareLink struct {
		ID         string        `json:"id"`
		ObjectKey  types.Hash256 `json:"objectKey"`
		SingleUse  bool          `json:"singleUse"`
		ExpiresAt  time.Time     `json:"expiresAt"`
		CreatedAt  time.Time     `json:"createdAt"`
		ConsumedAt *time.Time    `json:"consumedAt,omitempty"`
		RevokedAt  *time.Time    `json:"revokedAt,omitempty"`
	}

	ShareLinkRequest struct {
		ExpiresAt time.Time `json:"expiresAt"`
		SingleUse bool      `json:"singleUse"`
	}
)

func (m *SlabManager) CreateShareLink(ctx context.Context, account proto.Account, objectKey types.Hash256, req ShareLinkRequest) (ShareLink, error) {
	return m.store.CreateShareLink(account, objectKey, req)
}

func (m *SlabManager) ShareLinks(ctx context.Context, account proto.Account, limit int) ([]ShareLink, error) {
	return m.store.ShareLinks(account, limit)
}

func (m *SlabManager) RevokeShareLink(ctx context.Context, account proto.Account, id string) (ShareLink, error) {
	return m.store.RevokeShareLink(account, id)
}

func (m *SlabManager) SharedObjectByLink(ctx context.Context, account proto.Account, key types.Hash256, linkID string) (SharedObject, error) {
	return m.store.SharedObjectByLink(account, key, linkID)
}
