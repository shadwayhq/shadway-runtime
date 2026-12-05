// Package billingplan defines operational permissions, never commercial prices
// or balances. Metronome remains authoritative for contracts and allowances.
package billingplan

import (
	"errors"
	"time"
)

type Name string

const (
	Sandbox    Name = "sandbox"
	Developer  Name = "developer"
	Scale      Name = "scale"
	Enterprise Name = "enterprise"
)

type Limits struct {
	ExecutionSlots        int64            `json:"execution_slots"`
	OpenMandates          int64            `json:"open_mandates"`
	CreationsPerDay       int64            `json:"creations_per_day"`
	MaxLifetimeSeconds    int64            `json:"max_lifetime_seconds"`
	RetentionDays         int64            `json:"retention_days"`
	RequestsPerMinute     int64            `json:"requests_per_minute"`
	BurstPerSecond        int64            `json:"burst_per_second"`
	Users                 int64            `json:"users"`
	CustomCapabilities    int64            `json:"custom_capabilities"`
	PermanentUSNumbers    int64            `json:"permanent_us_numbers"`
	AutoTopup             bool             `json:"auto_topup"`
	Purchases             bool             `json:"purchases"`
	BYOK                  bool             `json:"byok"`
	BrowserSessionSeconds int64            `json:"browser_session_seconds"`
	BrowserSessions       int64            `json:"browser_sessions"`
	PhoneCallSeconds      int64            `json:"phone_call_seconds"`
	OutboundEmailsPerDay  int64            `json:"outbound_emails_per_day"`
	PeriodQuotas          map[string]int64 `json:"period_quotas,omitempty"`
}

// Standard returns an independently owned snapshot. Enterprise requires an
// explicit versioned configuration and never silently inherits standard terms.
func Standard(name Name) (Limits, error) {
	switch name {
	case Sandbox:
		return Limits{ExecutionSlots: 1, OpenMandates: 5, CreationsPerDay: 20, MaxLifetimeSeconds: 172800, RetentionDays: 7, RequestsPerMinute: 60, BurstPerSecond: 10, Users: 1, CustomCapabilities: 1, BYOK: true, BrowserSessionSeconds: 900, BrowserSessions: 1, PhoneCallSeconds: 300, OutboundEmailsPerDay: 25, PeriodQuotas: map[string]int64{
			"browser_active_milliseconds": 3600000, "standard_search_count": 50, "deep_search_count": 10, "inbound_email_count": 100, "sms_outbound_segments": 25, "phone_connected_milliseconds": 900000, "custom_capability_count": 100,
		}}, nil
	case Developer:
		return Limits{ExecutionSlots: 5, OpenMandates: 100, CreationsPerDay: 500, RetentionDays: 30, RequestsPerMinute: 600, BurstPerSecond: 50, Users: 5, CustomCapabilities: 10, PermanentUSNumbers: 1, AutoTopup: true, Purchases: true, BYOK: true}, nil
	case Scale:
		return Limits{ExecutionSlots: 20, OpenMandates: 1000, CreationsPerDay: 5000, RetentionDays: 90, RequestsPerMinute: 3000, BurstPerSecond: 200, Users: 25, CustomCapabilities: 100, PermanentUSNumbers: 1, AutoTopup: true, Purchases: true, BYOK: true}, nil
	default:
		return Limits{}, errors.New("billingplan: explicit plan configuration required")
	}
}

// SandboxPeriod uses fixed 30-day UTC intervals, not calendar months. Its
// activation must be recovered from the verified owner's original activation.
func SandboxPeriod(activation, now time.Time) (time.Time, time.Time, error) {
	if activation.IsZero() || now.Before(activation) {
		return time.Time{}, time.Time{}, errors.New("billingplan: sandbox is not activated")
	}
	const period = 30 * 24 * time.Hour
	elapsed := now.Sub(activation)
	start := activation.UTC().Add((elapsed / period) * period)
	end := start.Add(period)
	if !now.Before(end) {
		return time.Time{}, time.Time{}, errors.New("billingplan: unsupported activation interval")
	}
	return start, end, nil
}

func DayStart(now time.Time) time.Time {
	utc := now.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
}
