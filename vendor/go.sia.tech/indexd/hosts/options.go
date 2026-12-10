package hosts

import (
	"strings"
	"time"

	"go.sia.tech/coreutils/chain"
	"go.uber.org/zap"
)

type Option func(*HostManager)

func WithLogger(l *zap.Logger) Option {
	return func(m *HostManager) {
		m.log = l
	}
}

func WithScanner(scanner Scanner) Option {
	return func(m *HostManager) {
		m.scanner = scanner
	}
}

func WithAnnouncementMaxAge(maxAge time.Duration) Option {
	return func(m *HostManager) {
		m.announcementMaxAge = maxAge
	}
}

func WithScanFrequency(d time.Duration) Option {
	return func(m *HostManager) {
		m.scanFrequency = d
	}
}

func WithScanInterval(d time.Duration) Option {
	return func(m *HostManager) {
		m.scanInterval = d
	}
}

type (
	UsableHostQueryOpt func(*UsableHostsQueryOpts)

	UsableHostsQueryOpts struct {
		CountryCode *string
		Protocol    *chain.Protocol

		Location *[2]float64
	}
)

func WithCountry(countryCode string) UsableHostQueryOpt {
	return func(opts *UsableHostsQueryOpts) {
		countryCode = strings.ToUpper(countryCode)
		opts.CountryCode = &countryCode
	}
}

func WithProtocol(protocol chain.Protocol) UsableHostQueryOpt {
	return func(opts *UsableHostsQueryOpts) {
		opts.Protocol = &protocol
	}
}

func SortByDistance(lat, lng float64) UsableHostQueryOpt {
	return func(opts *UsableHostsQueryOpts) {
		opts.Location = &[2]float64{lat, lng}
	}
}
