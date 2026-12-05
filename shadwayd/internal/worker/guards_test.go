package worker

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/agent"
)

func TestGuardModeParsesAndRefusesTypos(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in      string
		want    agent.GuardMode
		wantErr bool
	}{
		{in: "", want: agent.GuardWarn},
		{in: "warn", want: agent.GuardWarn},
		{in: "enforce", want: agent.GuardEnforce},
		{in: "off", want: agent.GuardOff},
		{in: "enforced", wantErr: true},
	}
	for _, tc := range cases {
		got, err := guardMode(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("guardMode(%q) = %q, %v; want %q, err %v", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}
