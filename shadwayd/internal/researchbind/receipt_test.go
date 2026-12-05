package researchbind

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type receiptFixture struct {
	claimed     bool
	ciphertext  []byte
	completeErr error
	outcome     shadway.Result
	calls       int
	org         string
}

func (f *receiptFixture) ClaimResearchReceipt(context.Context, string, string, []byte) (storage.ProviderReceipt, error) {
	fresh := !f.claimed
	f.claimed = true
	return storage.ProviderReceipt{OrgID: f.org, Mode: "live", Ciphertext: append([]byte(nil), f.ciphertext...), Fresh: fresh}, nil
}
func (f *receiptFixture) CompleteResearchReceipt(_ context.Context, _ string, _ []byte, ciphertext []byte) error {
	if f.completeErr != nil {
		return f.completeErr
	}
	f.ciphertext = append([]byte(nil), ciphertext...)
	return nil
}
func (f *receiptFixture) Execute(context.Context, shadway.Execution) (shadway.Result, error) {
	f.calls++
	return f.outcome, nil
}

func TestResearchReceiptsReplayArtifactsWithoutPaidRedispatch(t *testing.T) {
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cost := int64(125)
	fixture := &receiptFixture{org: "org-one", outcome: shadway.Result{OK: true, CostNanoUSD: &cost, Artifacts: []artifact.Pending{{Kind: artifact.KindWebPage, MediaType: "text/plain", Text: "private research text"}}, Output: map[string]any{"found": true}}}
	channel := &durableChannel{store: fixture, channel: fixture, cipher: cipher}
	ex := shadway.Execution{IdempotencyKey: "exec:task:0:1", Action: shadway.Action{Name: "research.read"}}
	for range 2 {
		result, err := channel.Execute(context.Background(), ex)
		if err != nil || !result.OK || len(result.Artifacts) != 1 || result.Artifacts[0].Text != "private research text" || result.CostNanoUSD == nil || *result.CostNanoUSD != cost {
			t.Fatalf("replay lost evidence: %+v, %v", result, err)
		}
	}
	if fixture.calls != 1 {
		t.Fatal("replay issued paid request")
	}
	if bytes.Contains(fixture.ciphertext, []byte("private research text")) {
		t.Fatal("plaintext receipt stored")
	}
	fixture.org = "org-two"
	result, err := channel.Execute(context.Background(), ex)
	if err != nil || !result.Indeterminate || fixture.calls != 1 {
		t.Fatal("copied tenant receipt was decrypted or redispatched")
	}
}

func TestUncertainResearchNeverBlindlyRepeats(t *testing.T) {
	cases := []struct {
		name        string
		outcome     shadway.Result
		completeErr error
	}{
		{name: "provider uncertainty", outcome: shadway.Result{Indeterminate: true}},
		{name: "persistence failure", outcome: shadway.Result{OK: true}, completeErr: errors.New("database unavailable")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cipher, err := secrets.NewCipher(bytes.Repeat([]byte{1}, 32))
			if err != nil {
				t.Fatal(err)
			}
			fixture := &receiptFixture{org: "org", outcome: tc.outcome, completeErr: tc.completeErr}
			channel := &durableChannel{store: fixture, channel: fixture, cipher: cipher}
			for range 2 {
				result, err := channel.Execute(context.Background(), shadway.Execution{IdempotencyKey: "exec:task:0:1", Action: shadway.Action{Name: "research.search"}})
				if err != nil || !result.Indeterminate {
					t.Fatalf("uncertainty lost: %+v, %v", result, err)
				}
			}
			if fixture.calls != 1 {
				t.Fatal("uncertain request repeated")
			}
		})
	}
}
