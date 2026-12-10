package hosts

import (
	"errors"
	"time"

	proto4 "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/chain"
	"go.sia.tech/coreutils/rhp/v4"
	"go.sia.tech/indexd/geoip"
)

const (
	blocksPerMonth = 144 * 30
	oneTB          = 1e12
)

var (
	ErrNotFound = errors.New("host not found")

	ErrInvalidSortField = errors.New("invalid sort field")

	ErrInvalidAddress = errors.New("invalid host address")

	ErrInvalidHostKey = errors.New("invalid host key")
)
var (
	DefaultHostsQueryOpts = hostsQueryOpts{}

	DefaultUsabilitySettings = UsabilitySettings{
		MaxEgressPrice:     types.Siacoins(3000).Div64(oneTB),
		MaxIngressPrice:    types.Siacoins(3000).Div64(oneTB),
		MaxStoragePrice:    types.Siacoins(3000).Div64(oneTB).Div64(blocksPerMonth),
		MinCollateral:      types.Siacoins(100).Div64(oneTB).Div64(blocksPerMonth),
		MinProtocolVersion: rhp.ProtocolVersion502,

		CollateralTargetBytes: &defaultCollateralTargetBytes,
	}

	defaultCollateralTargetBytes uint64 = 1e12
)

type (
	HostQueryOpt func(*hostsQueryOpts)

	HostSortOpt struct {
		Field      string
		Descending bool
	}

	hostsQueryOpts struct {
		ActiveContracts *bool
		Blocked         *bool
		Usable          *bool
		PublicKeys      []types.PublicKey
		Sorting         []HostSortOpt
	}
)

func WithSorting(field string, descending bool) HostQueryOpt {
	return func(opts *hostsQueryOpts) {
		opts.Sorting = append(opts.Sorting, HostSortOpt{
			Field:      field,
			Descending: descending,
		})
	}
}

func WithUsable(usable bool) HostQueryOpt {
	return func(opts *hostsQueryOpts) {
		opts.Usable = &usable
	}
}

func WithBlocked(blocked bool) HostQueryOpt {
	return func(opts *hostsQueryOpts) {
		opts.Blocked = &blocked
	}
}

func WithActiveContracts(activeContracts bool) HostQueryOpt {
	return func(opts *hostsQueryOpts) {
		opts.ActiveContracts = &activeContracts
	}
}

func WithPublicKeys(hks []types.PublicKey) HostQueryOpt {
	return func(opts *hostsQueryOpts) {
		opts.PublicKeys = hks
	}
}

type (
	Host struct {
		PublicKey              types.PublicKey     `json:"publicKey"`
		LastAnnouncement       time.Time           `json:"lastAnnouncement"`
		LastFailedScan         time.Time           `json:"lastFailedScan"`
		LastSuccessfulScan     time.Time           `json:"lastSuccessfulScan"`
		NextScan               time.Time           `json:"nextScan"`
		ConsecutiveFailedScans int                 `json:"consecutiveFailedScans"`
		RecentUptime           float64             `json:"recentUptime"`
		Addresses              []chain.NetAddress  `json:"addresses"`
		CountryCode            string              `json:"countryCode"`
		Latitude               float64             `json:"latitude"`
		Longitude              float64             `json:"longitude"`
		Settings               proto4.HostSettings `json:"settings"`
		Usability              Usability           `json:"usability"`
		Blocked                bool                `json:"blocked"`
		BlockedReasons         []string            `json:"blockedReasons"`
		LostSectors            uint64              `json:"lostSectors"`
		UnpinnedSectors        uint64              `json:"unpinnedSectors"`
		AccountFunding         types.Currency      `json:"accountFunding"`
		TotalSpent             types.Currency      `json:"totalSpent"`
		StuckSince             time.Time           `json:"stuckSince,omitempty"`
		R1                     *int                `json:"r1,omitempty"`
		R2                     *int                `json:"r2,omitempty"`
	}
)

func (h Host) HasPoolSupport() bool {
	return h.Settings.ProtocolVersion.Cmp(rhp.ProtocolVersion510) >= 0
}

type (
	HostInfo struct {
		PublicKey     types.PublicKey    `json:"publicKey"`
		Addresses     []chain.NetAddress `json:"addresses"`
		CountryCode   string             `json:"countryCode"`
		Latitude      float64            `json:"latitude"`
		Longitude     float64            `json:"longitude"`
		GoodForUpload bool               `json:"goodForUpload"`
		R1            *int               `json:"r1,omitempty"`
		R2            *int               `json:"r2,omitempty"`
	}

	StuckHost struct {
		PublicKey       types.PublicKey `json:"publicKey"`
		StuckSince      time.Time       `json:"stuckSince"`
		UnpinnedSectors uint64          `json:"unpinnedSectors"`
	}

	Usability struct {
		Uptime              bool `json:"uptime"`
		MaxContractDuration bool `json:"maxContractDuration"`
		MaxCollateral       bool `json:"maxCollateral"`
		ProtocolVersion     bool `json:"protocolVersion"`
		PriceValidity       bool `json:"priceValidity"`
		AcceptingContracts  bool `json:"acceptingContracts"`

		QUIC   bool `json:"quic"`
		Siamux bool `json:"siamux"`

		ContractPrice   bool `json:"contractPrice"`
		Collateral      bool `json:"collateral"`
		StoragePrice    bool `json:"storagePrice"`
		IngressPrice    bool `json:"ingressPrice"`
		EgressPrice     bool `json:"egressPrice"`
		FreeSectorPrice bool `json:"freeSectorPrice"`
	}

	UsabilitySettings struct {
		MaxEgressPrice types.Currency `json:"maxEgressPrice"`

		MaxIngressPrice types.Currency `json:"maxIngressPrice"`

		MaxStoragePrice types.Currency `json:"maxStoragePrice"`

		MinCollateral types.Currency `json:"minCollateral"`

		MinProtocolVersion proto4.ProtocolVersion `json:"minProtocolVersion"`

		CollateralTargetBytes *uint64 `json:"collateralTargetBytes,omitempty"`
	}
)

func (h *Host) IsGood() bool {
	return h.Usability.Usable() && !h.Blocked
}

func (h *Host) IsGoodForServicing() bool {
	return h.Usability.UsableForServicing() && !h.Blocked
}

func (h *Host) GoodForUpload() bool {
	return h.IsGood() && h.StuckSince.IsZero() && h.Settings.RemainingStorage > 0
}

func (h *Host) Location() geoip.Location {
	return geoip.Location{
		CountryCode: h.CountryCode,
		Latitude:    h.Latitude,
		Longitude:   h.Longitude,
	}
}

func (hi *HostInfo) Location() geoip.Location {
	return geoip.Location{
		CountryCode: hi.CountryCode,
		Latitude:    hi.Latitude,
		Longitude:   hi.Longitude,
	}
}

var GoodUsability = Usability{
	Uptime:              true,
	MaxContractDuration: true,
	MaxCollateral:       true,
	ProtocolVersion:     true,
	PriceValidity:       true,
	AcceptingContracts:  true,

	QUIC:   true,
	Siamux: true,

	ContractPrice:   true,
	Collateral:      true,
	StoragePrice:    true,
	IngressPrice:    true,
	EgressPrice:     true,
	FreeSectorPrice: true,
}

func (u Usability) Usable() bool {
	return u == GoodUsability
}

func (u Usability) UsableForServicing() bool {
	u.AcceptingContracts = true
	return u == GoodUsability
}

func (u Usability) FailedChecks() []string {
	var reasons []string
	if !u.Uptime {
		reasons = append(reasons, "Uptime")
	}
	if !u.MaxContractDuration {
		reasons = append(reasons, "MaxContractDuration")
	}
	if !u.MaxCollateral {
		reasons = append(reasons, "MaxCollateral")
	}
	if !u.ProtocolVersion {
		reasons = append(reasons, "ProtocolVersion")
	}
	if !u.PriceValidity {
		reasons = append(reasons, "PriceValidity")
	}
	if !u.AcceptingContracts {
		reasons = append(reasons, "AcceptingContracts")
	}
	if !u.QUIC {
		reasons = append(reasons, "QUIC")
	}
	if !u.Siamux {
		reasons = append(reasons, "Siamux")
	}
	if !u.ContractPrice {
		reasons = append(reasons, "ContractPrice")
	}
	if !u.Collateral {
		reasons = append(reasons, "Collateral")
	}
	if !u.StoragePrice {
		reasons = append(reasons, "StoragePrice")
	}
	if !u.IngressPrice {
		reasons = append(reasons, "IngressPrice")
	}
	if !u.EgressPrice {
		reasons = append(reasons, "EgressPrice")
	}
	if !u.FreeSectorPrice {
		reasons = append(reasons, "FreeSectorPrice")
	}
	return reasons
}

var termsReasons = map[string]bool{
	"EgressPrice":         true,
	"IngressPrice":        true,
	"StoragePrice":        true,
	"FreeSectorPrice":     true,
	"ContractPrice":       true,
	"Collateral":          true,
	"MaxCollateral":       true,
	"MaxContractDuration": true,
	"AcceptingContracts":  true,
	"PriceValidity":       true,
}

func IsTermsReason(reason string) bool { return termsReasons[reason] }

func IsHealthReason(reason string) bool { return !IsTermsReason(reason) }

func HasHealthFailure(reasons []string) bool {
	for _, r := range reasons {
		if IsHealthReason(r) {
			return true
		}
	}
	return false
}

func HasOnlyTermsFailures(reasons []string) bool {
	if len(reasons) == 0 {
		return false
	}
	for _, r := range reasons {
		if !IsTermsReason(r) {
			return false
		}
	}
	return true
}
