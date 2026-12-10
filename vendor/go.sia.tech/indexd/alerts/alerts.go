package alerts

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"go.sia.tech/core/types"
	"lukechampine.com/frand"
)

const (
	SeverityInfo Severity = iota + 1

	SeverityWarning

	SeverityError

	SeverityCritical

	severityInfoStr     = "info"
	severityWarningStr  = "warning"
	severityErrorStr    = "error"
	severityCriticalStr = "critical"
)

var (
	ErrNotFound = errors.New("alert not found")
)

type Severity uint8

type (
	Alert struct {
		ID types.Hash256 `json:"id"`

		Severity Severity `json:"severity"`

		Message string `json:"message"`

		Data      map[string]any `json:"data,omitempty"`
		Timestamp time.Time      `json:"timestamp"`
	}

	Manager struct {
		mu     sync.Mutex
		alerts map[types.Hash256]Alert
	}
)

type (
	AlertOpt func(*alertQueryOpts)

	alertQueryOpts struct {
		Severity *Severity
	}
)

func WithSeverity(severity Severity) AlertOpt {
	return func(opts *alertQueryOpts) {
		opts.Severity = &severity
	}
}

func (s Severity) String() string {
	switch s {
	case SeverityInfo:
		return severityInfoStr
	case SeverityWarning:
		return severityWarningStr
	case SeverityError:
		return severityErrorStr
	case SeverityCritical:
		return severityCriticalStr
	default:
		panic(fmt.Sprintf("unrecognized severity %d", s))
	}
}

func (s *Severity) UnmarshalText(b []byte) error {
	switch string(b) {
	case severityInfoStr:
		*s = SeverityInfo
	case severityWarningStr:
		*s = SeverityWarning
	case severityErrorStr:
		*s = SeverityError
	case severityCriticalStr:
		*s = SeverityCritical
	default:
		return fmt.Errorf("unrecognized severity %s", b)
	}
	return nil
}

func (s Severity) MarshalJSON() ([]byte, error) {
	return fmt.Appendf(nil, "%q", s.String()), nil
}

func (s *Severity) UnmarshalJSON(b []byte) error {
	status := strings.Trim(string(b), `"`)
	switch status {
	case severityInfoStr:
		*s = SeverityInfo
	case severityWarningStr:
		*s = SeverityWarning
	case severityErrorStr:
		*s = SeverityError
	case severityCriticalStr:
		*s = SeverityCritical
	default:
		return fmt.Errorf("unrecognized severity: %v", status)
	}
	return nil
}

func NewManager() *Manager {
	return &Manager{
		alerts: make(map[types.Hash256]Alert),
	}
}

func (m *Manager) Alerts(offset, limit int, opts ...AlertOpt) ([]Alert, error) {
	err := validateOffsetLimit(offset, limit)
	if err != nil {
		return nil, err
	}

	var options alertQueryOpts
	for _, opt := range opts {
		opt(&options)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	filtered := make([]Alert, 0, len(m.alerts))
	for _, alert := range m.alerts {
		if options.Severity != nil && alert.Severity != *options.Severity {
			continue
		}
		filtered = append(filtered, alert)
	}

	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].Timestamp.After(filtered[j].Timestamp)
	})

	if offset >= len(filtered) {
		return nil, nil
	}
	filtered = filtered[offset:]

	if limit > 0 && limit < len(filtered) {
		filtered = filtered[:limit]
	}

	return filtered, nil
}

func (m *Manager) Alert(id types.Hash256) (Alert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	alert, ok := m.alerts[id]
	if !ok {
		return Alert{}, ErrNotFound
	}
	return alert, nil
}

func (m *Manager) DismissAlerts(ids ...types.Hash256) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		delete(m.alerts, id)
	}
}

func (m *Manager) RegisterAlert(alert Alert) error {
	if alert.ID == (types.Hash256{}) {
		return errors.New("cannot register alert with zero id")
	} else if alert.Timestamp.IsZero() {
		return errors.New("cannot register alert with zero timestamp")
	} else if alert.Severity == 0 {
		return errors.New("cannot register alert without severity")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.alerts[alert.ID] = alert
	return nil
}

func validateOffsetLimit(offset, limit int) error {
	if offset < 0 {
		return errors.New("offset can not be negative")
	} else if limit < 0 {
		return errors.New("limit can not be negative")
	}
	return nil
}

func RandomAlertID() types.Hash256 {
	return frand.Entropy256()
}
