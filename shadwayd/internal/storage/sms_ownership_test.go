package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

func TestSMSOwnershipRequiresAcceptedSendInSameTenantAndMode(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	other, _, _, _ := seedAgentFor(t, s)
	key := "sms-owner:" + org
	if _, fresh, err := s.ClaimSMSSend(ctx, key, org, "live", bytes.Repeat([]byte{1}, 32)); err != nil || !fresh {
		t.Fatalf("claim: %v", err)
	}
	if owned, err := s.OwnsSMSMessage(ctx, org, "live", "message"); err != nil || owned {
		t.Fatal("unresolved send established ownership")
	}
	if err := s.CompleteSMSSend(ctx, key, org, "live", json.RawMessage(`{"ok":true,"output":{"message_id":"message"}}`)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		org     string
		mode    string
		message string
		want    bool
	}{
		{name: "owner", org: org, mode: "live", message: "message", want: true},
		{name: "other tenant", org: other, mode: "live", message: "message"},
		{name: "other mode", org: org, mode: "test", message: "message"},
		{name: "unknown message", org: org, mode: "live", message: "other"},
		{name: "empty message", org: org, mode: "live"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owned, err := s.OwnsSMSMessage(ctx, tc.org, tc.mode, tc.message)
			if err != nil || owned != tc.want {
				t.Fatalf("ownership=%v, %v", owned, err)
			}
		})
	}
}
