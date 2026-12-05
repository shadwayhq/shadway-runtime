package billingplan

import (
	"testing"
	"time"
)

func TestSandboxPeriodUsesActivationRatherThanMonth(t *testing.T) {
	activation := time.Date(2026, 1, 31, 23, 30, 0, 0, time.UTC)
	cases := []struct {
		name       string
		now        time.Time
		wantPeriod int64
	}{
		{name: "activation", now: activation, wantPeriod: 0},
		{name: "calendar rollover", now: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), wantPeriod: 0},
		{name: "just before reset", now: activation.Add(30*24*time.Hour - time.Nanosecond), wantPeriod: 0},
		{name: "exact reset", now: activation.Add(30 * 24 * time.Hour), wantPeriod: 1},
		{name: "return after upgrade", now: activation.Add(91 * 24 * time.Hour), wantPeriod: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := SandboxPeriod(activation, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			want := activation.Add(time.Duration(tc.wantPeriod) * 30 * 24 * time.Hour)
			if !start.Equal(want) || end.Sub(start) != 30*24*time.Hour {
				t.Fatalf("period=%v..%v want start %v", start, end, want)
			}
		})
	}
}

func TestStandardPlansDoNotShareMutableQuotas(t *testing.T) {
	first, err := Standard(Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	first.PeriodQuotas["sms_outbound_segments"] = 900
	second, err := Standard(Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	if second.PeriodQuotas["sms_outbound_segments"] != 25 || second.Purchases || second.AutoTopup || !second.BYOK {
		t.Fatal("sandbox restrictions changed")
	}
	for _, name := range []Name{Developer, Scale} {
		plan, err := Standard(name)
		if err != nil {
			t.Fatal(err)
		}
		if plan.MaxLifetimeSeconds != 0 || !plan.Purchases || plan.PermanentUSNumbers != 1 {
			t.Fatalf("paid permissions = %+v", plan)
		}
	}
	if _, err := Standard(Enterprise); err == nil {
		t.Fatal("enterprise silently inherited limits")
	}
}
