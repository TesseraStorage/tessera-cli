package slabs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
)

type (
	SealedObject struct {
		EncryptedDataKey []byte      `json:"encryptedDataKey"`
		Slabs            []SlabSlice `json:"slabs"`

		DataSignature types.Signature `json:"dataSignature"`

		EncryptedMetadataKey []byte `json:"encryptedMetadataKey,omitempty"`
		EncryptedMetadata    []byte `json:"encryptedMetadata,omitempty"`

		MetadataSignature types.Signature `json:"metadataSignature"`

		CreatedAt time.Time `json:"createdAt"`
		UpdatedAt time.Time `json:"updatedAt"`
	}

	SlabSlice struct {
		Version       uint8          `json:"version"`
		EncryptionKey EncryptionKey  `json:"encryptionKey"`
		MinShards     uint           `json:"minShards"`
		Sectors       []PinnedSector `json:"sectors"`
		Offset        uint32         `json:"offset"`
		Length        uint32         `json:"length"`
	}

	SharedObject struct {
		Slabs []SlabSlice `json:"slabs"`
	}

	ObjectEvent struct {
		Key       types.Hash256 `json:"key"`
		Deleted   bool          `json:"deleted"`
		UpdatedAt time.Time     `json:"updatedAt"`

		Object *SealedObject `json:"object,omitempty"`
	}

	Cursor struct {
		After time.Time
		Key   types.Hash256
	}

	ObjectSlab struct {
		ID     SlabID `json:"id"`
		Offset uint32 `json:"offset"`
		Length uint32 `json:"length"`
	}

	PinObjectRequest struct {
		ID               types.Hash256 `json:"id"`
		EncryptedDataKey []byte        `json:"encryptedDataKey"`
		Slabs            []ObjectSlab  `json:"slabs"`

		DataSignature types.Signature `json:"dataSignature"`

		EncryptedMetadataKey []byte `json:"encryptedMetadataKey,omitempty"`
		EncryptedMetadata    []byte `json:"encryptedMetadata,omitempty"`

		MetadataSignature types.Signature `json:"metadataSignature"`
	}
)

func (pr *PinObjectRequest) DataSigHash() types.Hash256 {
	h := types.NewHasher()
	pr.ID.EncodeTo(h.E)
	h.E.Write(pr.EncryptedDataKey)
	return h.Sum()
}

func (pr *PinObjectRequest) MetaSigHash() types.Hash256 {
	h := types.NewHasher()
	pr.ID.EncodeTo(h.E)
	h.E.Write(pr.EncryptedMetadataKey)
	h.E.Write(pr.EncryptedMetadata)
	return h.Sum()
}

func (pr *PinObjectRequest) VerifyDataSignature(pk types.PublicKey) error {
	if !pk.VerifyHash(pr.DataSigHash(), pr.DataSignature) {
		return fmt.Errorf("%w: invalid data signature", ErrInvalidObjectSignature)
	}
	return nil
}

func (pr *PinObjectRequest) VerifyMetadataSignature(pk types.PublicKey) error {
	if !pk.VerifyHash(pr.MetaSigHash(), pr.MetadataSignature) {
		return fmt.Errorf("%w: invalid metadata signature", ErrInvalidObjectSignature)
	}
	return nil
}

func (pr *PinObjectRequest) VerifySignatures(pk types.PublicKey) error {
	return errors.Join(pr.VerifyDataSignature(pk), pr.VerifyMetadataSignature(pk))
}

func (o *SharedObject) Size() uint64 {
	var size uint64
	for _, ss := range o.Slabs {
		size += uint64(ss.Length)
	}
	return size
}

const MaxMetadataSize = 1024

var (
	ErrInvalidObjectSignature = errors.New("invalid object signature")

	ErrObjectNotFound = errors.New("object not found")

	ErrObjectMinimumSlabs = errors.New("object must have at least one slab")

	ErrObjectMetadataLimitExceeded = fmt.Errorf("object metadata size limit (%d) exceeded", MaxMetadataSize)

	ErrObjectUnpinnedSlab = errors.New("object contains unpinned slab")

	ErrObjectDuplicateSlab = errors.New("object contains duplicate slab")
)

func (so *SealedObject) ID() types.Hash256 {
	return ObjectID(so.Slabs)
}

func (so *SealedObject) PinRequest() PinObjectRequest {
	os := make([]ObjectSlab, len(so.Slabs))
	for i, slab := range so.Slabs {
		os[i] = ObjectSlab{
			ID:     slab.Digest(),
			Offset: slab.Offset,
			Length: slab.Length,
		}
	}
	return PinObjectRequest{
		ID:                   so.ID(),
		EncryptedDataKey:     so.EncryptedDataKey,
		Slabs:                os,
		DataSignature:        so.DataSignature,
		EncryptedMetadataKey: so.EncryptedMetadataKey,
		EncryptedMetadata:    so.EncryptedMetadata,
		MetadataSignature:    so.MetadataSignature,
	}
}

func (so *SealedObject) Sign(pk types.PrivateKey) {
	so.DataSignature = pk.SignHash(so.DataSigHash())
	so.MetadataSignature = pk.SignHash(so.MetaSigHash())
}

func ObjectID(slabs []SlabSlice) types.Hash256 {
	h := types.NewHasher()
	for _, slab := range slabs {
		slabID := slab.Digest()
		h.E.Write(slabID[:])
		h.E.WriteUint64(uint64(slab.Offset)<<32 | uint64(slab.Length))
	}
	return h.Sum()
}

func pinnedObjectID(slabs []ObjectSlab) types.Hash256 {
	h := types.NewHasher()
	for _, slab := range slabs {
		slab.ID.EncodeTo(h.E)
		h.E.WriteUint64(uint64(slab.Offset)<<32 | uint64(slab.Length))
	}
	return h.Sum()
}

func (so *SealedObject) DataSigHash() types.Hash256 {
	h := types.NewHasher()
	so.ID().EncodeTo(h.E)
	h.E.Write(so.EncryptedDataKey)
	return h.Sum()
}

func (so *SealedObject) MetaSigHash() types.Hash256 {
	h := types.NewHasher()
	so.ID().EncodeTo(h.E)
	h.E.Write(so.EncryptedMetadataKey)
	h.E.Write(so.EncryptedMetadata)
	return h.Sum()
}

func (so *SealedObject) VerifyDataSignature(pk types.PublicKey) error {
	if !pk.VerifyHash(so.DataSigHash(), so.DataSignature) {
		return fmt.Errorf("%w: invalid data signature", ErrInvalidObjectSignature)
	}
	return nil
}

func (so *SealedObject) VerifyMetadataSignature(pk types.PublicKey) error {
	if !pk.VerifyHash(so.MetaSigHash(), so.MetadataSignature) {
		return fmt.Errorf("%w: invalid metadata signature", ErrInvalidObjectSignature)
	}
	return nil
}

func (so *SealedObject) VerifySignatures(pk types.PublicKey) error {
	return errors.Join(so.VerifyDataSignature(pk), so.VerifyMetadataSignature(pk))
}

func (m *SlabManager) Object(ctx context.Context, account proto.Account, key types.Hash256) (SealedObject, error) {
	return m.store.Object(account, key)
}

type AccountPurge struct {
	Objects int64 `json:"objects"`
	Slabs   int64 `json:"slabs"`
}

func (m *SlabManager) PurgeAccountFiles(ctx context.Context, account proto.Account) (AccountPurge, error) {
	return m.store.PurgeAccountFiles(account)
}

func (m *SlabManager) PurgeAccountFilesUserInitiated(ctx context.Context, account proto.Account) (AccountPurge, error) {
	return m.store.PurgeAccountFilesUserInitiated(account)
}

func (m *SlabManager) DeleteObject(ctx context.Context, account proto.Account, objectKey types.Hash256) error {
	return m.store.DeleteObject(account, objectKey)
}

func (m *SlabManager) PinObject(ctx context.Context, account proto.Account, obj PinObjectRequest) error {
	if err := validatePinObjectRequest(obj); err != nil {
		return err
	} else if err := obj.VerifySignatures(types.PublicKey(account)); err != nil {
		return err
	}
	return m.store.PinObject(account, obj)
}

func validatePinObjectRequest(obj PinObjectRequest) error {
	switch {
	case len(obj.Slabs) == 0:
		return ErrObjectMinimumSlabs
	case len(obj.EncryptedMetadata) > MaxMetadataSize:
		return fmt.Errorf("%w: got %d bytes", ErrObjectMetadataLimitExceeded, len(obj.EncryptedMetadata))
	case pinnedObjectID(obj.Slabs) != obj.ID:
		return fmt.Errorf("%w: object ID does not match slabs", ErrInvalidObjectSignature)
	}
	seen := make(map[SlabID]struct{}, len(obj.Slabs))
	for i, slab := range obj.Slabs {
		if _, ok := seen[slab.ID]; ok {
			return fmt.Errorf("%w: slab %d: %v", ErrObjectDuplicateSlab, i, slab.ID)
		}
		seen[slab.ID] = struct{}{}
	}
	return nil
}

func (m *SlabManager) ListObjects(ctx context.Context, account proto.Account, cursor Cursor, limit int) ([]ObjectEvent, error) {
	return m.store.ListObjects(account, cursor, limit)
}

func (m *SlabManager) SharedObject(ctx context.Context, account proto.Account, key types.Hash256) (SharedObject, error) {
	return m.store.SharedObject(account, key)
}

type EncryptionKey [32]byte

func (k EncryptionKey) MarshalJSON() ([]byte, error) {
	return json.Marshal(base64.StdEncoding.EncodeToString(k[:]))
}

func (k *EncryptionKey) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	decoded, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return err
	} else if len(decoded) != 32 {
		return fmt.Errorf("invalid encryption key length: expected 32, got %d", len(decoded))
	}
	copy(k[:], decoded)
	return nil
}

func (s SlabSlice) Pin() SlabPinParams {
	return SlabPinParams{
		Version:       s.Version,
		EncryptionKey: s.EncryptionKey,
		MinShards:     s.MinShards,
		Sectors:       slices.Clone(s.Sectors),
	}
}

func (s SlabPinParams) Slice(offset, length uint32) SlabSlice {
	return SlabSlice{
		Version:       s.Version,
		EncryptionKey: s.EncryptionKey,
		MinShards:     s.MinShards,
		Sectors:       slices.Clone(s.Sectors),
		Offset:        offset,
		Length:        length,
	}
}

func (s PinnedSlab) Slice(offset, length uint32) SlabSlice {
	return SlabSlice{
		Version:       s.Version,
		EncryptionKey: s.EncryptionKey,
		MinShards:     s.MinShards,
		Sectors:       slices.Clone(s.Sectors),
		Offset:        offset,
		Length:        length,
	}
}
