package contracttypes

import (
	"fmt"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/rhp/v4"
)

const (
	ContractStatePending = ContractState(iota)
	ContractStateActive
	ContractStateResolved
	ContractStateExpired
	ContractStateRejected
)

const MaxContractSize = 10 * 1 << 40

const (
	MinContractGrowthRate = 32 << 30

	MaxContractGrowthRate = 256 << 30
)

var MinHostCollateral = types.Siacoins(1)

type (
	ContractState uint

	ContractSpending struct {
		AppendSector types.Currency `json:"appendSector"`
		FreeSector   types.Currency `json:"freeSector"`
		FundAccount  types.Currency `json:"fundAccount"`
		SectorRoots  types.Currency `json:"sectorRoots"`
	}

	Contract struct {
		ID          types.FileContractID `json:"id"`
		HostKey     types.PublicKey      `json:"hostKey"`
		Formation   time.Time            `json:"formation"`
		RenewedFrom types.FileContractID `json:"renewedFrom"`

		NextPrune            time.Time `json:"nextPrune"`
		LastBroadcastAttempt time.Time `json:"lastBroadcastAttempt"`

		RevisionNumber     uint64         `json:"revisionNumber"`
		ProofHeight        uint64         `json:"proofHeight"`
		ExpirationHeight   uint64         `json:"expirationHeight"`
		Capacity           uint64         `json:"capacity"`
		Size               uint64         `json:"size"`
		InitialAllowance   types.Currency `json:"initialAllowance"`
		RemainingAllowance types.Currency `json:"remainingAllowance"`
		TotalCollateral    types.Currency `json:"totalCollateral"`

		RenewedTo      types.FileContractID `json:"renewedTo"`
		UsedCollateral types.Currency       `json:"usedCollateral"`
		ContractPrice  types.Currency       `json:"contractPrice"`
		MinerFee       types.Currency       `json:"minerFee"`

		Good     bool             `json:"good"`
		State    ContractState    `json:"state"`
		Spending ContractSpending `json:"spending"`

		AppendReady bool `json:"appendReady"`
	}
)

func (c Contract) GoodForAccountFunding(target types.Currency) error {
	switch {
	case !c.Good:
		return fmt.Errorf("contract is not good")
	case c.RemainingAllowance.Cmp(target) < 0:
		return fmt.Errorf("not enough remaining allowance to fund accounts, need %s, have %s", target, c.RemainingAllowance)
	default:
		return nil
	}
}

func (c Contract) inRenewWindow(renewWindow, height uint64) bool {
	return c.ProofHeight <= height+renewWindow
}

func (c Contract) GoodForAppend(settings proto.HostSettings, renewWindow, height, period uint64) error {
	prices := settings.Prices
	maxRenewableSize := MaxRenewableContractSize(settings, period)
	switch {
	case !c.Good:
		return fmt.Errorf("contract is not good")
	case c.Size >= maxRenewableSize:
		return fmt.Errorf("contract has reached maximum renewable size: %d >= %d", c.Size, maxRenewableSize)
	case c.ProofHeight <= height:
		return fmt.Errorf("contract is not revisable")
	case c.inRenewWindow(renewWindow, height):
		return fmt.Errorf("contract is in renew window")
	case c.Size < c.Capacity:
		return nil
	}

	appendUsage := prices.RPCAppendSectorsCost(1, c.ExpirationHeight-height)
	renterCost, hostCollateral := appendUsage.RenterCost(), appendUsage.HostRiskedCollateral()
	remainingCollateral := c.TotalCollateral.Sub(c.UsedCollateral)
	if c.RemainingAllowance.Cmp(renterCost) < 0 {
		return fmt.Errorf("not enough remaining allowance to append a sector, need %s, have %s", renterCost, c.RemainingAllowance)
	} else if remainingCollateral.Cmp(hostCollateral) < 0 {
		return fmt.Errorf("not enough remaining collateral to append a sector, need %s, have %s", hostCollateral, remainingCollateral)
	}
	return nil
}

func (c Contract) GoodForRefresh(settings proto.HostSettings, fundTarget types.Currency, renewWindow, height, period uint64) error {
	if c.inRenewWindow(renewWindow, height) {
		return fmt.Errorf("contract is in renew window")
	}

	duration := c.ExpirationHeight - height
	_, collateral := ContractFunding(settings, c.Size, fundTarget, duration)
	var totalCollateral types.Currency
	if settings.ProtocolVersion.Cmp(rhp.ProtocolVersion502) >= 0 {
		totalCollateral = c.UsedCollateral.Add(collateral)
	} else {
		totalCollateral = c.TotalCollateral.Add(collateral)
	}
	maxRenewableSize := MaxRenewableContractSize(settings, period)
	switch {
	case !c.Good:
		return fmt.Errorf("contract is not good")
	case c.Size >= maxRenewableSize:
		return fmt.Errorf("contract has reached maximum renewable size: %d >= %d", c.Size, maxRenewableSize)
	case c.ProofHeight <= height:
		return fmt.Errorf("contract is not revisable")
	case totalCollateral.Cmp(settings.MaxCollateral) > 0:
		return fmt.Errorf("host's max collateral %s is less than estimated collateral %s for refresh", settings.MaxCollateral, totalCollateral)
	default:
		return nil
	}
}

func (s ContractState) String() string {
	switch s {
	case ContractStatePending:
		return "pending"
	case ContractStateActive:
		return "active"
	case ContractStateResolved:
		return "resolved"
	case ContractStateExpired:
		return "expired"
	case ContractStateRejected:
		return "rejected"
	default:
		return ""
	}
}

func (s ContractState) MarshalText() ([]byte, error) {
	if str := s.String(); str == "" {
		return nil, fmt.Errorf("unknown contract state %v", s)
	} else {
		return []byte(str), nil
	}
}

func (s *ContractState) UnmarshalText(b []byte) error {
	switch string(b) {
	case "pending":
		*s = ContractStatePending
		return nil
	case "active":
		*s = ContractStateActive
		return nil
	case "resolved":
		*s = ContractStateResolved
		return nil
	case "expired":
		*s = ContractStateExpired
		return nil
	case "rejected":
		*s = ContractStateRejected
		return nil
	default:
		return fmt.Errorf("unknown contract state %v", s)
	}
}

func MaxRenewableContractSize(hostSettings proto.HostSettings, period uint64) uint64 {
	maxCollateral := hostSettings.MaxCollateral
	sectorUsage := hostSettings.Prices.RPCAppendSectorsCost(1, period+proto.ProofWindow)
	sectorCollateral := sectorUsage.HostRiskedCollateral()
	if sectorCollateral.IsZero() {
		sectorCollateral = types.NewCurrency64(1)
	}
	maxSectors := maxCollateral.Div(sectorCollateral)
	maxSectorsSize := maxSectors.Mul64(proto.SectorSize).Big()
	maxSize := uint64(MaxContractSize)
	if maxSectorsSize.IsUint64() {
		maxSize = min(maxSize, maxSectorsSize.Uint64())
	}

	maxSize = maxSize * 8 / 10

	maxSize = (maxSize / proto.SectorSize) * proto.SectorSize
	return maxSize
}

func ContractFunding(settings proto.HostSettings, existingData uint64, minAllowance types.Currency, duration uint64) (allowance, collateral types.Currency) {
	multiplier := 1 + (existingData / MinContractGrowthRate)
	contractGrowth := min(MinContractGrowthRate*multiplier, MaxContractGrowthRate) / proto.SectorSize
	uploadCost := settings.Prices.RPCWriteSectorCost(proto.SectorSize).RenterCost().Mul64(contractGrowth)
	downloadCost := settings.Prices.RPCReadSectorCost(proto.SectorSize).RenterCost().Mul64(contractGrowth)
	storeCost := settings.Prices.RPCAppendSectorsCost(contractGrowth, duration).RenterCost()
	allowance = uploadCost.Add(storeCost).Add(downloadCost)
	if allowance.Cmp(minAllowance) < 0 {
		allowance = minAllowance
	}

	collateral = proto.MaxHostCollateral(settings.Prices, storeCost)
	if collateral.Cmp(settings.MaxCollateral) > 0 {
		collateral = settings.MaxCollateral
	}
	if collateral.Cmp(MinHostCollateral) < 0 {
		collateral = MinHostCollateral
	}
	return
}
