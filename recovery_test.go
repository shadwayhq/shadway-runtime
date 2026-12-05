package shadway

import "testing"

func TestRecoveryDefaultsDistinguishUnknownFromFailure(t *testing.T) {
	write := Action{Name: "email.send", Effect: EffectWrite}
	if got := DecideRecovery(RecoveryPolicy{}, write, RecoveryIndeterminate, 1); got.Response != RecoveryReconcile {
		t.Fatalf("indeterminate write = %s, want reconcile", got.Response)
	}
	if got := DecideRecovery(RecoveryPolicy{}, write, RecoveryDefinitiveFailure, 1); got.Response != RecoveryReplan {
		t.Fatalf("definitive failure = %s, want replan", got.Response)
	}
	read := Action{Name: "browser.read", Effect: EffectRead}
	if got := DecideRecovery(RecoveryPolicy{}, read, RecoveryTemporaryDenial, 1); got.Response != RecoveryRetry {
		t.Fatalf("temporary read denial = %s, want retry", got.Response)
	}
}

func TestRecoveryAttemptBudgetEscalates(t *testing.T) {
	policy := RecoveryPolicy{Rules: []RecoveryRule{{Condition: RecoveryTemporaryDenial, Response: RecoveryRetry, MaxAttempts: 3}}}
	action := Action{Name: "browser.read", Effect: EffectRead}
	if got := DecideRecovery(policy, action, RecoveryTemporaryDenial, 2); got.Response != RecoveryRetry {
		t.Fatalf("attempt 2 = %s, want retry", got.Response)
	}
	if got := DecideRecovery(policy, action, RecoveryTemporaryDenial, 3); got.Response != RecoveryEscalate {
		t.Fatalf("attempt 3 = %s, want escalate", got.Response)
	}
}

func TestRecoveryPolicyRejectsBlindEffectRetry(t *testing.T) {
	policy := RecoveryPolicy{Rules: []RecoveryRule{{Condition: RecoveryIndeterminate, Response: RecoveryRetry}}}
	if err := policy.Validate(); err == nil {
		t.Fatal("indeterminate effect retry was accepted")
	}
	policy = RecoveryPolicy{Rules: []RecoveryRule{{Condition: RecoverySecurityViolation, Response: RecoveryReplan}}}
	if err := policy.Validate(); err == nil {
		t.Fatal("security violation replan was accepted")
	}
}
