package service

import (
	"os"
	"slices"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// TestWorkspaceEventTypesMatchContract holds the producer registry to the
// contract enum, so a type the service emits can always be projected and a
// type the contract promises always has a producer-side subject.
func TestWorkspaceEventTypesMatchContract(t *testing.T) {
	raw, err := os.ReadFile("../../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Enum []string `yaml:"enum"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(doc.Components.Schemas["WorkspaceEventType"].Enum)
	slices.Sort(want)
	if got := WorkspaceEventTypes(); !slices.Equal(got, want) {
		t.Fatalf("registry %v != contract %v", got, want)
	}
}

func TestNewWorkspaceEvent(t *testing.T) {
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.FixedZone("x", 3600))
	ev, err := NewWorkspaceEvent(WorkspaceEventAutomationPaused, "mnd_1", "k", map[string]any{"automation": "mnd_1"}, at)
	if err != nil {
		t.Fatal(err)
	}
	if ev.SubjectType != "automation" || string(ev.Data) != `{"automation":"mnd_1"}` || ev.OccurredAt.Location() != time.UTC {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := NewWorkspaceEvent("automation.exploded", "x", "k", nil, at); err == nil {
		t.Fatal("unknown type accepted")
	}
	if got := mustWorkspaceEvent("nope.nope", "x", "k", nil, at); got != nil {
		t.Fatalf("mustWorkspaceEvent of unknown type = %+v, want none", got)
	}
}
