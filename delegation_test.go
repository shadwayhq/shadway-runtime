package shadway

import (
	"testing"
	"time"
)

func TestDelegationAttenuatesAndVerifies(t *testing.T) {
	signer := newHMACSigner()
	m := sampleMandate()
	m.Capabilities = []string{"browser", "email"}
	m.Prohibitions = []string{"change_password"}
	m.Limits.MaxSpendMinor = 1_000
	signed, err := m.Sign(signer)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := IssueDelegation(signed, "browser", signer)
	if err != nil {
		t.Fatal(err)
	}
	chain, err = chain.Attenuate(DelegationConstraints{
		ID: "subtask-1", Subject: "browser-session", Capabilities: []string{"browser"},
		Prohibitions: []string{"add_payment_method", "change_password"}, MaxSpendMinor: 500,
		ExpiresAt: signed.ExpiresAt.Add(-time.Hour),
	}, signer)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDelegation(signed, chain, signer); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

func TestDelegationRejectsWideningAndTampering(t *testing.T) {
	signer := newHMACSigner()
	m := sampleMandate()
	m.Capabilities = []string{"browser"}
	m.Prohibitions = []string{"change_password"}
	m.Limits.MaxSpendMinor = 1_000
	signed, err := m.Sign(signer)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := IssueDelegation(signed, "browser", signer)
	if err != nil {
		t.Fatal(err)
	}

	_, err = chain.Attenuate(DelegationConstraints{
		ID: "wider", Subject: "worker", Capabilities: []string{"browser", "email"},
		Prohibitions: []string{"change_password"}, MaxSpendMinor: 1_000, ExpiresAt: signed.ExpiresAt,
	}, signer)
	if err == nil {
		t.Fatal("widened capability was accepted")
	}

	tampered := append(DelegationChain(nil), chain...)
	tampered[0].MaxSpendMinor++
	if err := VerifyDelegation(signed, tampered, signer); err == nil {
		t.Fatal("tampered grant verified")
	}
}
