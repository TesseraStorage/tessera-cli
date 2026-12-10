package slabs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
)

const (
	minRecoveryProbability = 99.99

	maxTotalShards = 256

	maxSlabVersion = 1

	RecoveryWindow = 30 * 24 * time.Hour
)

var (
	ErrSlabNotFound = errors.New("slab not found")

	ErrSlabInUse = errors.New("slab is in use by an object")

	ErrUnrecoverable = errors.New("slab is unrecoverable")

	ErrBadHosts = errors.New("slab has too many sectors on bad hosts")

	ErrMinShards = errors.New("slab has invalid number of minimum shards")

	ErrUnsupportedSlabVersion = errors.New("unsupported slab version")
)

type (
	SlabID types.Hash256

	Sector struct {
		Root types.Hash256 `json:"root"`

		ContractID *types.FileContractID `json:"contractID,omitempty"`

		HostKey *types.PublicKey `json:"host,omitempty"`
	}

	Slab struct {
		ID            SlabID        `json:"id"`
		Version       uint8         `json:"version"`
		EncryptionKey EncryptionKey `json:"encryptionKey"`
		MinShards     uint          `json:"minShards"`
		Sectors       []Sector      `json:"sectors"`
		PinnedAt      time.Time     `json:"pinnedAt"`
	}

	PinnedSector struct {
		Root    types.Hash256   `json:"root"`
		HostKey types.PublicKey `json:"hostKey"`
	}

	SlabPinParams struct {
		Version       uint8          `json:"version"`
		EncryptionKey EncryptionKey  `json:"encryptionKey"`
		MinShards     uint           `json:"minShards"`
		Sectors       []PinnedSector `json:"sectors"`
	}

	PinnedSlab struct {
		ID            SlabID         `json:"id"`
		Version       uint8          `json:"version"`
		EncryptionKey EncryptionKey  `json:"encryptionKey"`
		MinShards     uint           `json:"minShards"`
		Sectors       []PinnedSector `json:"sectors"`
	}

	SlabObject struct {
		Account  proto.Account
		ObjectID types.Hash256
	}
)

func (s SlabID) String() string {
	return types.Hash256(s).String()
}

func (s SlabID) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

func (s *SlabID) UnmarshalText(b []byte) error {
	return (*types.Hash256)(s).UnmarshalText(b)
}

func (s SlabPinParams) Digest() SlabID {
	return slabDigest(s.Version, s.MinShards, s.EncryptionKey, s.Sectors)
}

func (s SlabSlice) Digest() SlabID {
	return slabDigest(s.Version, s.MinShards, s.EncryptionKey, s.Sectors)
}

func slabDigest(version uint8, minShards uint, ec [32]byte, sectors []PinnedSector) SlabID {
	hasher := types.NewHasher()
	if version > 0 {
		hasher.E.WriteUint8(version)
	}
	hasher.E.WriteUint64(uint64(minShards))
	hasher.E.Write(ec[:])
	for _, sector := range sectors {
		hasher.E.Write(sector.Root[:])
	}
	return SlabID(hasher.Sum())
}

func (s SlabPinParams) Size() uint64 {
	return uint64(len(s.Sectors)) * proto.SectorSize
}

func (s SlabPinParams) DataSize() uint64 {
	return uint64(s.MinShards) * proto.SectorSize
}

func (s SlabPinParams) Validate() error {
	if s.Version > maxSlabVersion {
		return fmt.Errorf("%w: %d", ErrUnsupportedSlabVersion, s.Version)
	} else if s.EncryptionKey == ([32]byte{}) {
		return errors.New("encryption key is empty")
	} else if err := ValidateECParams(int(s.MinShards), len(s.Sectors)); err != nil {
		return err
	}

	hks := make(map[types.PublicKey]struct{}, len(s.Sectors))
	for i, sector := range s.Sectors {
		if sector.Root == (types.Hash256{}) {
			return fmt.Errorf("sector %d invalid: root is empty", i)
		} else if sector.HostKey == (types.PublicKey{}) {
			return fmt.Errorf("sector %d invalid: host key is empty", i)
		} else if _, exists := hks[sector.HostKey]; exists {
			return fmt.Errorf("sector %d is invalid: duplicate host key %q", i, sector.HostKey)
		}
		hks[sector.HostKey] = struct{}{}
	}

	return nil
}

func (m *SlabManager) PinSlabs(ctx context.Context, account proto.Account, nextIntegrityCheck time.Time, toPin ...SlabPinParams) ([]SlabID, error) {
	for i := range toPin {
		if err := toPin[i].Validate(); err != nil {
			return nil, fmt.Errorf("slab %d invalid: %w", i, err)
		}
	}
	return m.store.PinSlabs(account, nextIntegrityCheck, toPin...)
}

func (m *SlabManager) UnpinSlab(ctx context.Context, account proto.Account, slabID SlabID) error {
	return m.store.UnpinSlab(account, slabID)
}

func (m *SlabManager) Slabs(ctx context.Context, account proto.Account, slabIDs []SlabID) ([]Slab, error) {
	return m.store.Slabs(account, slabIDs)
}

func (m *SlabManager) PinnedSlab(ctx context.Context, account proto.Account, slabID SlabID) (PinnedSlab, error) {
	return m.store.PinnedSlab(account, slabID)
}

func (m *SlabManager) SlabIDs(ctx context.Context, account proto.Account, offset, limit int) ([]SlabID, error) {
	return m.store.SlabIDs(account, offset, limit)
}

func (m *SlabManager) PruneSlabs(ctx context.Context, account proto.Account, cutoff time.Time) error {
	return m.store.PruneSlabs(account, cutoff)
}

func ValidateECParams(dataShards, totalShards int) error {

	const (
		minRedundancy = 1.5
		maxRedundancy = 4
	)
	switch {
	case totalShards > maxTotalShards:
		return fmt.Errorf("total number of shards %d exceeds maximum of %d", totalShards, maxTotalShards)
	case dataShards == 0:
		return errors.New("data shards cannot be zero")
	case totalShards == 0:
		return errors.New("total shards cannot be zero")
	case dataShards > totalShards:
		return fmt.Errorf("data shards %d cannot be greater than total shards %d", dataShards, totalShards)
	case dataShards > 255:
		return fmt.Errorf("data shards %d exceeds maximum of 255", dataShards)
	case totalShards-dataShards > 255:
		return fmt.Errorf("parity shards %d exceeds maximum of 255", totalShards-dataShards)
	}

	redundancy := float64(totalShards) / float64(dataShards)
	if redundancy < minRedundancy {
		return fmt.Errorf("redundancy of %0.2f is too low", redundancy)
	} else if redundancy > maxRedundancy {
		return fmt.Errorf("redundancy of %0.2f is too high", redundancy)
	}

	const recoveryProbability = 0.75
	q := 1 - recoveryProbability
	term := math.Pow(q, float64(totalShards))
	for i := range dataShards {
		term *= float64(totalShards-i) / float64(i+1) * (recoveryProbability / q)
	}
	sum := term
	for i := dataShards; i < totalShards; i++ {
		term *= float64(totalShards-i) / float64(i+1) * (recoveryProbability / q)
		sum += term
	}
	prob := sum * 100
	if prob < minRecoveryProbability {

		return fmt.Errorf("not enough redundancy %d-of-%d: recovery probability %0.2f%% is below minimum threshold of %0.2f%%", dataShards, totalShards, math.Floor(prob*100)/100, minRecoveryProbability)
	}
	return nil
}
