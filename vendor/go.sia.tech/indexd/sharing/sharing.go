package sharing

import (
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/keys"
	"go.sia.tech/indexd/slabs"
)

const (
	NonceSize = 32

	EncryptionKeySize = 72

	MaxDescriptionSize = 1024

	MaxMetadataSize = slabs.MaxMetadataSize
)

var (
	ErrSharingKeyNotFound = errors.New("sharing key not found")

	ErrSharingKeyExists = errors.New("sharing key already exists")

	ErrSharedObjectNotFound = errors.New("shared object not found")

	ErrSharedObjectConflict = errors.New("shared object conflicts with existing attachment")

	ErrInvalidRequest = errors.New("invalid request")
)

type (
	Nonce [NonceSize]byte

	Key struct {
		Account     types.PublicKey `json:"account"`
		PublicKey   types.PublicKey `json:"publicKey"`
		Nonce       Nonce           `json:"nonce"`
		Description string          `json:"description"`

		ObjectCount uint64 `json:"objectCount"`

		ObjectSize uint64 `json:"objectSize"`

		PinnedData uint64 `json:"pinnedData"`

		PinnedSize uint64     `json:"pinnedSize"`
		ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
		CreatedAt  time.Time  `json:"createdAt"`
		UpdatedAt  time.Time  `json:"updatedAt"`
	}

	KeyStats struct {
		ObjectCount uint64     `json:"objectCount"`
		ObjectSize  uint64     `json:"objectSize"`
		PinnedData  uint64     `json:"pinnedData"`
		PinnedSize  uint64     `json:"pinnedSize"`
		ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
		CreatedAt   time.Time  `json:"createdAt"`
		UpdatedAt   time.Time  `json:"updatedAt"`
	}

	KeyRequest struct {
		PublicKey   types.PublicKey `json:"publicKey"`
		Signature   types.Signature `json:"signature"`
		Nonce       Nonce           `json:"nonce"`
		Description string          `json:"description"`
		ExpiresAt   *time.Time      `json:"expiresAt,omitempty"`
	}

	SharedObjectRequest struct {
		ObjectID             types.Hash256   `json:"objectID"`
		EncryptedDataKey     []byte          `json:"encryptedDataKey"`
		DataSignature        types.Signature `json:"dataSignature"`
		EncryptedMetadataKey []byte          `json:"encryptedMetadataKey,omitempty"`
		EncryptedMetadata    []byte          `json:"encryptedMetadata,omitempty"`
		MetadataSignature    types.Signature `json:"metadataSignature"`
	}
)

func (r KeyRequest) SigHash() types.Hash256 {
	h := types.NewHasher()
	h.E.WriteString("indexd/sharing-key/create/v1")
	r.PublicKey.EncodeTo(h.E)
	h.E.Write(r.Nonce[:])
	h.E.WriteString(r.Description)
	h.E.WriteBool(r.ExpiresAt != nil)
	if r.ExpiresAt != nil {
		h.E.WriteTime(*r.ExpiresAt)
	}
	return h.Sum()
}

func (r *KeyRequest) Sign(privateKey types.PrivateKey) {
	r.PublicKey = privateKey.PublicKey()
	r.Signature = privateKey.SignHash(r.SigHash())
}

func (r KeyRequest) VerifySignature() error {
	if !r.PublicKey.VerifyHash(r.SigHash(), r.Signature) {
		return fmt.Errorf("%w: invalid signature", ErrInvalidRequest)
	}
	return nil
}

func (k Key) Stats() KeyStats {
	return KeyStats{
		ObjectCount: k.ObjectCount,
		ObjectSize:  k.ObjectSize,
		PinnedData:  k.PinnedData,
		PinnedSize:  k.PinnedSize,
		ExpiresAt:   k.ExpiresAt,
		CreatedAt:   k.CreatedAt,
		UpdatedAt:   k.UpdatedAt,
	}
}

func (r KeyRequest) validate() error {
	switch {
	case r.PublicKey == (types.PublicKey{}):
		return fmt.Errorf("%w: public key is required", ErrInvalidRequest)
	case r.Nonce == (Nonce{}):
		return fmt.Errorf("%w: nonce is required", ErrInvalidRequest)
	case r.ExpiresAt != nil && r.ExpiresAt.Before(time.Now()):
		return fmt.Errorf("%w: expires at must be in the future", ErrInvalidRequest)
	case len(r.Description) > MaxDescriptionSize:
		return fmt.Errorf("%w: description exceeds %d bytes", ErrInvalidRequest, MaxDescriptionSize)
	}
	return nil
}

func (r SharedObjectRequest) validate() error {
	switch {
	case r.ObjectID == (types.Hash256{}):
		return fmt.Errorf("%w: object ID is required", ErrInvalidRequest)
	case len(r.EncryptedDataKey) != EncryptionKeySize:
		return fmt.Errorf("%w: encrypted data key must be %d bytes", ErrInvalidRequest, EncryptionKeySize)
	case len(r.EncryptedMetadataKey) != 0 && len(r.EncryptedMetadataKey) != EncryptionKeySize:
		return fmt.Errorf("%w: encrypted metadata key must be %d bytes", ErrInvalidRequest, EncryptionKeySize)
	case len(r.EncryptedMetadata) > MaxMetadataSize:
		return fmt.Errorf("%w: encrypted metadata exceeds %d bytes", ErrInvalidRequest, MaxMetadataSize)
	}
	return nil
}

func (r SharedObjectRequest) dataSigHash() types.Hash256 {
	h := types.NewHasher()
	r.ObjectID.EncodeTo(h.E)
	h.E.Write(r.EncryptedDataKey)
	return h.Sum()
}

func (r SharedObjectRequest) metaSigHash() types.Hash256 {
	h := types.NewHasher()
	r.ObjectID.EncodeTo(h.E)
	h.E.Write(r.EncryptedMetadataKey)
	h.E.Write(r.EncryptedMetadata)
	return h.Sum()
}

func (r *SharedObjectRequest) Sign(sharingKey types.PrivateKey) {
	r.DataSignature = sharingKey.SignHash(r.dataSigHash())
	r.MetadataSignature = sharingKey.SignHash(r.metaSigHash())
}

func (r SharedObjectRequest) VerifySignatures(sharingKey types.PublicKey) error {
	if !sharingKey.VerifyHash(r.dataSigHash(), r.DataSignature) {
		return fmt.Errorf("%w: invalid data signature", ErrInvalidRequest)
	} else if !sharingKey.VerifyHash(r.metaSigHash(), r.MetadataSignature) {
		return fmt.Errorf("%w: invalid metadata signature", ErrInvalidRequest)
	}
	return nil
}

func (n Nonce) MarshalText() ([]byte, error) {
	return []byte(hex.EncodeToString(n[:])), nil
}

func (n *Nonce) UnmarshalText(b []byte) error {
	if len(b) != hex.EncodedLen(NonceSize) {
		return fmt.Errorf("invalid nonce: expected %d hex characters, got %d", hex.EncodedLen(NonceSize), len(b))
	}
	_, err := hex.Decode(n[:], b)
	return err
}

func DeriveSharingKey(key types.PrivateKey, nonce Nonce) types.PrivateKey {
	buf := keys.Derive(key[:], nonce[:], []byte("share key"), 32)
	defer clear(buf)
	return types.NewPrivateKeyFromSeed(buf)
}
