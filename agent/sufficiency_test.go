package agent

import "testing"

func TestCheckSufficiency(t *testing.T) {
	asr := func(status EpistemicStatus) Assertion { return Assertion{Status: status} }
	cases := []struct {
		name   string
		req    ExecutionRequirements
		basis  []Assertion
		wantOK bool
	}{
		{
			name:   "no requirement is always sufficient",
			req:    ExecutionRequirements{},
			basis:  nil,
			wantOK: true,
		},
		{
			name:   "one established meets a plausible floor",
			req:    ExecutionRequirements{MinBasis: 1, MinStatus: StatusPlausible},
			basis:  []Assertion{asr(StatusEstablished)},
			wantOK: true,
		},
		{
			name:   "uncertain does not meet a plausible floor",
			req:    ExecutionRequirements{MinBasis: 1, MinStatus: StatusPlausible},
			basis:  []Assertion{asr(StatusUncertain)},
			wantOK: false,
		},
		{
			name:   "a contradicted assertion never qualifies",
			req:    ExecutionRequirements{MinBasis: 1, MinStatus: StatusPlausible},
			basis:  []Assertion{asr(StatusContradicted)},
			wantOK: false,
		},
		{
			name:   "two required, two established",
			req:    ExecutionRequirements{MinBasis: 2, MinStatus: StatusCorroborated},
			basis:  []Assertion{asr(StatusEstablished), asr(StatusCorroborated)},
			wantOK: true,
		},
		{
			name:   "two required, only one qualifies",
			req:    ExecutionRequirements{MinBasis: 2, MinStatus: StatusCorroborated},
			basis:  []Assertion{asr(StatusEstablished), asr(StatusPlausible)},
			wantOK: false,
		},
		{
			name:   "extra weak citations do not spoil enough strong ones",
			req:    ExecutionRequirements{MinBasis: 1, MinStatus: StatusEstablished},
			basis:  []Assertion{asr(StatusUncertain), asr(StatusEstablished), asr(StatusUnsupported)},
			wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, reason := CheckSufficiency(tc.req, tc.basis)
			if ok != tc.wantOK {
				t.Errorf("ok = %v (reason %q), want %v", ok, reason, tc.wantOK)
			}
			if !ok && reason == "" {
				t.Error("an insufficient result must carry a reason")
			}
		})
	}
}
