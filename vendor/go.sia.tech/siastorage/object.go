package siastorage

import (
	"context"
	"crypto/cipher"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/keys"
	"go.sia.tech/indexd/slabs"
	"golang.org/x/crypto/chacha20poly1305"
	"lukechampine.com/frand"
)

type SealedObject struct {
	slabs.SealedObject
}

func (so *SealedObject) Open(appKey types.PrivateKey) (Object, error) {
	return objectFromSealedObject(so.SealedObject, appKey)
}

type Object struct {
	dataKey   []byte
	slabs     []slabs.SlabSlice
	metadata  json.RawMessage
	createdAt time.Time
	updatedAt time.Time
}

func (o *Object) ID() types.Hash256 {
	return slabs.ObjectID(o.slabs)
}

func (o *Object) CreatedAt() time.Time {
	return o.createdAt
}

func (o *Object) UpdatedAt() time.Time {
	return o.updatedAt
}

func (o *Object) Seal(appKey types.PrivateKey) SealedObject {
	objectID := o.ID()

	seal := func(keyCipher cipher.AEAD, plaintext []byte) []byte {
		nonce := frand.Bytes(keyCipher.NonceSize())
		return keyCipher.Seal(nonce, nonce, plaintext, nil)
	}
	encryptedDataKey := seal(dataKeyCipher(appKey, objectID), o.dataKey)

	var encryptedMetaKey, encryptedMetadata []byte
	if len(o.metadata) > 0 {
		metaDataKey := frand.Bytes(32)
		encryptedMetaKey = seal(metadataKeyCipher(appKey, objectID), metaDataKey)
		encryptedMetadata = seal(metadataCipher(metaDataKey), o.metadata)
	}

	so := SealedObject{slabs.SealedObject{
		EncryptedDataKey:     encryptedDataKey,
		Slabs:                cloneSlabs(o.slabs),
		EncryptedMetadataKey: encryptedMetaKey,
		EncryptedMetadata:    encryptedMetadata,
		CreatedAt:            o.createdAt,
		UpdatedAt:            o.updatedAt,
	}}
	so.Sign(appKey)
	return so
}

func (o *Object) Size() uint64 {
	var size uint64
	for _, ss := range o.slabs {
		size += uint64(ss.Length)
	}
	return size
}

func (o *Object) UnsafeDataKey() [32]byte {
	var key [32]byte
	copy(key[:], o.dataKey)
	return key
}

func (o *Object) Slabs() []slabs.SlabSlice {
	return cloneSlabs(o.slabs)
}

func (o *Object) Metadata() json.RawMessage {
	return slices.Clone(o.metadata)
}

func (o *Object) UpdateMetadata(meta json.RawMessage) {
	o.metadata = slices.Clone(meta)
}

func NewEmptyObject() Object {
	now := time.Now()
	return Object{
		dataKey:   frand.Bytes(32),
		createdAt: now,
		updatedAt: now,
	}
}

func NewUnsafeObject(dataKey [32]byte, ss []slabs.SlabSlice) Object {
	now := time.Now()
	return Object{
		dataKey:   dataKey[:],
		slabs:     cloneSlabs(ss),
		createdAt: now,
		updatedAt: now,
	}
}

type ObjectEvent struct {
	Key       types.Hash256
	Deleted   bool
	UpdatedAt time.Time
	Object    *Object
}

func (s *SDK) ObjectEvents(ctx context.Context, cursor slabs.Cursor, limit int) ([]ObjectEvent, error) {
	raw, err := s.app.ListObjects(ctx, s.appKey, cursor, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list object events: %w", err)
	}
	events := make([]ObjectEvent, len(raw))
	for i, ev := range raw {
		events[i] = ObjectEvent{
			Key:       ev.Key,
			Deleted:   ev.Deleted,
			UpdatedAt: ev.UpdatedAt,
		}
		if ev.Object != nil {
			so := SealedObject{*ev.Object}
			obj, err := so.Open(s.appKey)
			if err != nil {
				return nil, fmt.Errorf("failed to unseal object: %w", err)
			}
			events[i].Object = &obj
		}
	}
	return events, nil
}

func (s *SDK) Object(ctx context.Context, objectKey types.Hash256) (Object, error) {
	lo, err := s.app.Object(ctx, s.appKey, objectKey)
	if err != nil {
		return Object{}, fmt.Errorf("failed to get locked object: %w", err)
	}
	so := SealedObject{lo}
	return so.Open(s.appKey)
}

func (s *SDK) CreateSharedObjectURL(ctx context.Context, objectKey types.Hash256, validUntil time.Time) (string, error) {
	obj, err := s.Object(ctx, objectKey)
	if err != nil {
		return "", fmt.Errorf("failed to get object: %w", err)
	}
	return s.app.CreateSharedObjectURL(ctx, s.appKey, obj.ID(), obj.dataKey, validUntil)
}

func cloneSlabs(ss []slabs.SlabSlice) []slabs.SlabSlice {
	cloned := slices.Clone(ss)
	for i := range cloned {
		cloned[i].Sectors = slices.Clone(cloned[i].Sectors)
	}
	return cloned
}

func dataKeyCipher(appKey types.PrivateKey, objectID types.Hash256) cipher.AEAD {
	key := keys.Derive(appKey, objectID[:], []byte("dataKey"), 32)
	cipher, _ := chacha20poly1305.NewX(key)
	return cipher
}

func metadataKeyCipher(appKey types.PrivateKey, objectID types.Hash256) cipher.AEAD {
	key := keys.Derive(appKey, objectID[:], []byte("metadataKey"), 32)
	cipher, _ := chacha20poly1305.NewX(key)
	return cipher
}

func metadataCipher(metadataKey []byte) cipher.AEAD {
	cipher, _ := chacha20poly1305.NewX(metadataKey)
	return cipher
}

func unlockEncryptedMetadata(metadataKey, encryptedMeta []byte) (json.RawMessage, error) {
	if len(encryptedMeta) == 0 {
		return nil, nil
	}
	metadataCipher := metadataCipher(metadataKey)
	if len(encryptedMeta) < metadataCipher.NonceSize() {
		return nil, fmt.Errorf("encrypted metadata too short")
	}
	nonce := encryptedMeta[:metadataCipher.NonceSize()]
	metadata, err := metadataCipher.Open(nil, nonce, encryptedMeta[metadataCipher.NonceSize():], nil)
	if err != nil {
		return nil, fmt.Errorf("failed to unlock metadata: %w", err)
	}
	return metadata, nil
}

func objectFromSealedObject(so slabs.SealedObject, appKey types.PrivateKey) (Object, error) {
	obj := Object{
		slabs:     cloneSlabs(so.Slabs),
		createdAt: so.CreatedAt,
		updatedAt: so.UpdatedAt,
	}
	objectID := obj.ID()
	if so.ID() != objectID {
		return Object{}, fmt.Errorf("object ID mismatch")
	} else if err := so.VerifySignatures(appKey.PublicKey()); err != nil {
		return Object{}, err
	}

	decryptKey := func(keyCipher cipher.AEAD, encryptedKey []byte) ([]byte, error) {
		if len(encryptedKey) < keyCipher.NonceSize() {
			return nil, fmt.Errorf("encrypted key is too short")
		}
		nonce := encryptedKey[:keyCipher.NonceSize()]
		var err error
		key, err := keyCipher.Open(nil, nonce, encryptedKey[keyCipher.NonceSize():], nil)
		if err != nil {
			return nil, fmt.Errorf("failed to unlock key: %w", err)
		}
		return key, nil
	}
	var err error
	obj.dataKey, err = decryptKey(dataKeyCipher(appKey, objectID), so.EncryptedDataKey)
	if err != nil {
		return Object{}, fmt.Errorf("failed to unlock data key: %w", err)
	}
	if len(so.EncryptedMetadata) > 0 {
		metaDataKey, err := decryptKey(metadataKeyCipher(appKey, objectID), so.EncryptedMetadataKey)
		if err != nil {
			return Object{}, fmt.Errorf("failed to unlock metadata key: %w", err)
		}
		obj.metadata, err = unlockEncryptedMetadata(metaDataKey, so.EncryptedMetadata)
		if err != nil {
			return Object{}, fmt.Errorf("failed to unlock metadata: %w", err)
		}
	}
	return obj, nil
}
