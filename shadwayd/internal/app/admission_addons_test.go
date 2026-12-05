package app

import (
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
)

func TestAdmissionAddons(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	hasPhone := func(addon string) bool { return addon == "phone" }
	cases := []struct {
		name    string
		mailbox bool
		addons  []string
		want    []string
		wantErr bool
	}{
		{name: "mailbox only", mailbox: true, want: []string{"mailbox"}},
		{name: "adds listed", mailbox: true, addons: []string{"phone"}, want: []string{"mailbox", "phone"}},
		{name: "drops no provider", addons: []string{"phone", "browser"}, want: []string{"phone"}},
		{name: "dedupes", mailbox: true, addons: []string{"mailbox", "phone", "phone"}, want: []string{"mailbox", "phone"}},
		{name: "unknown", addons: []string{"fax"}, wantErr: true},
		{name: "provisions at grant", addons: []string{"sms"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{AdmissionGrantMailbox: tc.mailbox, AdmissionAddons: tc.addons}
			got, err := admissionAddons(cfg, hasPhone, quiet)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
