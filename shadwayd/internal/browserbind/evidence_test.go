package browserbind

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestGradeRun(t *testing.T) {
	t0 := time.Date(2026, 10, 9, 14, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	step := func(class EffectClass, s int, resolution string) storage.OperationEffect {
		sent := at(s)
		return storage.OperationEffect{
			Params:        []byte(fmt.Sprintf(`{"class":%q}`, class.String())),
			DispatchingAt: &sent, ResolvedAt: &sent,
			Status: storage.EffectResolved, Resolution: resolution,
		}
	}
	capture := func(id string, s int) storage.BrowserCapture {
		return storage.BrowserCapture{ID: id, CreatedAt: at(s)}
	}
	cases := []struct {
		name         string
		effects      []storage.OperationEffect
		caps         []storage.BrowserCapture
		wantEvidence []string
		wantObserved bool
	}{
		{
			name:         "a run that only read is an observation",
			effects:      []storage.OperationEffect{step(ClassReadNavigation, 1, storage.ResolutionApplied), step(ClassFormPreparation, 2, storage.ResolutionApplied)},
			caps:         []storage.BrowserCapture{capture("bcp_1", 3), capture("bcp_2", 4)},
			wantEvidence: []string{"bcp_1", "bcp_2"},
			wantObserved: true,
		},
		{
			name:    "a read with nothing captured proves nothing",
			effects: []storage.OperationEffect{step(ClassReadNavigation, 1, storage.ResolutionApplied)},
		},
		{
			name:         "a change is proven only by what was captured after it",
			effects:      []storage.OperationEffect{step(ClassReversibleWrite, 5, storage.ResolutionApplied)},
			caps:         []storage.BrowserCapture{capture("bcp_before", 3), capture("bcp_after", 6)},
			wantEvidence: []string{"bcp_after"},
		},
		{
			name:         "a change that did not happen leaves the run an observation",
			effects:      []storage.OperationEffect{step(ClassExternalCommunication, 5, storage.ResolutionNotApplied)},
			caps:         []storage.BrowserCapture{capture("bcp_1", 3)},
			wantEvidence: []string{"bcp_1"},
			wantObserved: true,
		},
		{
			name:    "a payment is never proven by the run that made it",
			effects: []storage.OperationEffect{step(ClassFinancial, 5, storage.ResolutionApplied)},
			caps:    []storage.BrowserCapture{capture("bcp_receipt", 6)},
		},
		{
			name:    "a step whose class can't be read counts as a change",
			effects: []storage.OperationEffect{{Params: []byte(`{}`), DispatchingAt: ptrTime(at(5))}},
			caps:    []storage.BrowserCapture{capture("bcp_before", 3)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evidence, observed := gradeRun(tc.effects, tc.caps)
			if !slices.Equal(evidence, tc.wantEvidence) || observed != tc.wantObserved {
				t.Fatalf("gradeRun = %v, observed %t; want %v, observed %t", evidence, observed, tc.wantEvidence, tc.wantObserved)
			}
		})
	}
}
