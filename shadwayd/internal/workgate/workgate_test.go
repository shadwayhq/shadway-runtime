package workgate

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type reader struct {
	version string
	err     error
}

func (r *reader) GetActiveAppVersion(context.Context) (string, error) { return r.version, r.err }

func TestGate(t *testing.T) {
	cases := []struct {
		name   string
		active string
		err    error
		want   bool
	}{
		{name: "this version is active", active: "v2", want: true},
		{name: "another version is active", active: "v3", want: false},
		{name: "no deploy has named a version", err: storage.ErrNotFound, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := New(&reader{version: tc.active, err: tc.err}, "v2", slog.New(slog.NewTextHandler(io.Discard, nil)))
			g.Start(context.Background())
			defer g.Stop()
			if got := g.Open(); got != tc.want {
				t.Fatalf("Open = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestGateKeepsItsAnswerWhenTheReadFails proves a failed read neither opens a
// superseded runtime nor closes the active one.
func TestGateKeepsItsAnswerWhenTheReadFails(t *testing.T) {
	r := &reader{version: "v3"}
	g := New(r, "v2", slog.New(slog.NewTextHandler(io.Discard, nil)))
	g.refresh(context.Background())
	r.err = errors.New("database away")
	g.refresh(context.Background())
	if g.Open() {
		t.Fatal("a failed read reopened a superseded runtime")
	}
	r.version, r.err = "v2", nil
	g.refresh(context.Background())
	if !g.Open() {
		t.Fatal("the gate did not reopen once this version was active again")
	}
}

func TestNilGateIsOpen(t *testing.T) {
	var g *Gate
	if !g.Open() {
		t.Fatal("a nil gate is closed")
	}
	g2 := New(&reader{}, "v1", slog.New(slog.NewTextHandler(io.Discard, nil)))
	g2.Stop() // without Start
}
