package slabs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.uber.org/zap"
	"lukechampine.com/frand"
)

const (
	SectorLost = CheckSectorsResult(iota)

	SectorFailed

	SectorSuccess
)

var (
	errInsufficientServiceAccountBalance = errors.New("insufficient service account balance")
	errHostUnreachable                   = errors.New("host unreachable")
)

type (
	SectorVerifier struct {
		am             AccountManager
		hosts          HostClient
		log            *zap.Logger
		serviceAccount types.PrivateKey
	}

	CheckSectorsResult int
)

func NewSectorVerifier(am AccountManager, hosts HostClient, serviceAccount types.PrivateKey, log *zap.Logger) *SectorVerifier {
	return &SectorVerifier{am: am, hosts: hosts, log: log.Named("verifier"), serviceAccount: serviceAccount}
}

func (v *SectorVerifier) UpdateBalance(hostKey types.PublicKey, usage proto.Usage) error {
	if err := v.am.DebitServiceAccount(hostKey, v.account(), usage.RenterCost()); err != nil {
		return fmt.Errorf("failed to update service account balance: %w", err)
	}
	return nil
}

func (v *SectorVerifier) ResetBalance(hostKey types.PublicKey) error {
	if err := v.am.ResetAccountBalance(hostKey, v.account()); err != nil {
		return fmt.Errorf("failed to reset service account balance: %w", err)
	}
	return nil
}

func (v *SectorVerifier) VerifySectors(ctx context.Context, hostKey types.PublicKey, roots []types.Hash256) ([]CheckSectorsResult, error) {
	log := v.log.With(zap.Stringer("hostKey", hostKey))

	budget, err := v.am.ServiceAccountBalance(hostKey, v.account())
	if err != nil {
		return nil, fmt.Errorf("failed to get service account balance: %w", err)
	}

	var results []CheckSectorsResult
	var resetOnce sync.Once
	for _, root := range roots {
		prices, err := v.hosts.Prices(ctx, hostKey)
		if err != nil {
			if ctx.Err() != nil {
				return results, ctx.Err()
			}
			log.Debug("failed to fetch host prices", zap.Error(err))
			return results, errHostUnreachable
		}

		usage := prices.RPCReadSectorCost(proto.LeafSize)
		cost := usage.RenterCost()

		if budget.Cmp(cost) < 0 {
			return results, errInsufficientServiceAccountBalance
		}

		budget = budget.Sub(cost)
		if err := v.UpdateBalance(hostKey, usage); err != nil {
			return results, fmt.Errorf("failed to update service account balance: %w", err)
		}

		segment := frand.Uint64n(proto.LeavesPerSector)
		release := v.hosts.TrackInflightRead(hostKey)
		_, err = v.hosts.ReadSector(ctx, v.serviceAccount, hostKey, root, io.Discard, segment*proto.LeafSize, proto.LeafSize)
		release()
		if err != nil && ctx.Err() != nil {
			return results, err
		}

		if err == nil {
			results = append(results, SectorSuccess)
		} else if isErrLostSector(err) {
			results = append(results, SectorLost)
		} else {
			log.Debug("failed to verify sector",
				zap.Stringer("sector", root),
				zap.Error(err),
			)
			results = append(results, SectorFailed)
		}

		if isErrNotEnoughFunds(err) {
			resetOnce.Do(func() { v.ResetBalance(hostKey) })

			continue
		}
	}
	return results, nil
}

func (v *SectorVerifier) account() proto.Account {
	return proto.Account(v.serviceAccount.PublicKey())
}
