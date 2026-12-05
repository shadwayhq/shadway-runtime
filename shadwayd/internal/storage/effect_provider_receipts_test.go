package storage

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
)

func TestResearchReceiptClaimIsConcurrentAndImmutable(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	seedTask(t, s, org, mandate, mandate, 1)
	operationID := "exec:" + mandate + ":0:0"
	request := admitReq(org, mandate, operationID)
	request.Action = "research.search"
	request.Capability = request.Action
	request.Addon = "research"
	if _, err := s.AdmitEffectIntent(ctx, request, func(EntitlementSnapshot) AdmitDecision { return AdmitDecision{Admit: true} }, nil); err != nil {
		t.Fatal(err)
	}
	hash := bytes.Repeat([]byte{1}, 32)
	const callers = 12
	results := make([]ProviderReceipt, callers)
	failures := make([]error, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], failures[i] = s.ClaimResearchReceipt(ctx, operationID, request.Action, hash)
		}()
	}
	close(start)
	wg.Wait()
	fresh := 0
	for i, err := range failures {
		if err != nil {
			t.Fatal(err)
		}
		if results[i].Fresh {
			fresh++
		}
		if results[i].OrgID != org {
			t.Fatal("wrong receipt tenant")
		}
	}
	if fresh != 1 {
		t.Fatalf("fresh claims=%d", fresh)
	}
	ciphertext := bytes.Repeat([]byte{3}, 64)
	if err := s.CompleteResearchReceipt(ctx, operationID, hash, ciphertext); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteResearchReceipt(ctx, operationID, hash, ciphertext); err != nil {
		t.Fatal(err)
	}
	replay, err := s.ClaimResearchReceipt(ctx, operationID, request.Action, hash)
	if err != nil || replay.Fresh || !bytes.Equal(replay.Ciphertext, ciphertext) {
		t.Fatalf("receipt replay: %+v, %v", replay, err)
	}
	if _, err := s.ClaimResearchReceipt(ctx, operationID, request.Action, bytes.Repeat([]byte{2}, 32)); !errors.Is(err, ErrProviderReceiptConflict) {
		t.Fatalf("changed request: %v", err)
	}
	if err := s.CompleteResearchReceipt(ctx, operationID, hash, bytes.Repeat([]byte{4}, 64)); !errors.Is(err, ErrProviderReceiptConflict) {
		t.Fatalf("changed result: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `update effect_intents set provider_request_hash=null where operation_id=$1`, operationID); err == nil {
		t.Fatal("request claim reset")
	}
	// Operational retention may remove the encrypted result, but never its claim.
	if _, err := s.pool.Exec(ctx, `update effect_intents set provider_result_cipher=null where operation_id=$1`, operationID); err != nil {
		t.Fatal(err)
	}
	replay, err = s.ClaimResearchReceipt(ctx, operationID, request.Action, hash)
	if err != nil || replay.Fresh || len(replay.Ciphertext) != 0 {
		t.Fatal("retention granted new dispatch permission")
	}
}
