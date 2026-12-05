package shadway

import "fmt"

// RecoveryCondition is the closed set of runtime outcomes a mandate may map
// to a response. It is intentionally not an expression language.
type RecoveryCondition string

const (
	RecoveryTemporaryDenial     RecoveryCondition = "temporary_denial"
	RecoveryDefinitiveFailure   RecoveryCondition = "definitive_failure"
	RecoveryIndeterminate       RecoveryCondition = "indeterminate"
	RecoveryVerificationRefute  RecoveryCondition = "verification_refuted"
	RecoveryVerificationUnknown RecoveryCondition = "verification_unknown"
	RecoverySecurityViolation   RecoveryCondition = "security_violation"
)

// RecoveryResponse is what the durable loop does after a classified outcome.
type RecoveryResponse string

const (
	RecoveryRetry     RecoveryResponse = "retry"
	RecoveryReconcile RecoveryResponse = "reconcile"
	RecoveryReplan    RecoveryResponse = "replan"
	RecoveryEscalate  RecoveryResponse = "escalate"
	RecoveryAbort     RecoveryResponse = "abort"
)

// RecoveryRule maps one condition to one response with a bounded attempt
// budget. Capability optionally narrows it to an action namespace.
type RecoveryRule struct {
	Condition   RecoveryCondition `json:"condition"`
	Response    RecoveryResponse  `json:"response"`
	Capability  string            `json:"capability,omitempty"`
	MaxAttempts int               `json:"max_attempts,omitempty"`
}

// RecoveryPolicy is signed mandate policy. Rules are evaluated in order;
// defaults apply when none matches.
type RecoveryPolicy struct {
	Rules []RecoveryRule `json:"rules,omitempty"`
}

// Validate rejects malformed or duplicate recovery mappings at issuance.
func (p RecoveryPolicy) Validate() error {
	seen := make(map[string]struct{}, len(p.Rules))
	for i, rule := range p.Rules {
		if !rule.Condition.valid() {
			return fmt.Errorf("recovery rule %d: unknown condition %q", i, rule.Condition)
		}
		if !rule.Response.valid() {
			return fmt.Errorf("recovery rule %d: unknown response %q", i, rule.Response)
		}
		if rule.MaxAttempts < 0 {
			return fmt.Errorf("recovery rule %d: max attempts must be non-negative", i)
		}
		if rule.Condition == RecoveryIndeterminate && rule.Response == RecoveryRetry {
			return fmt.Errorf("recovery rule %d: an indeterminate effect must reconcile, not retry blindly", i)
		}
		if rule.Condition == RecoverySecurityViolation && rule.Response != RecoveryEscalate && rule.Response != RecoveryAbort {
			return fmt.Errorf("recovery rule %d: a security violation may only escalate or abort", i)
		}
		if rule.MaxAttempts > 0 && rule.Response != RecoveryRetry && rule.Response != RecoveryReconcile {
			return fmt.Errorf("recovery rule %d: attempt budgets apply only to retry or reconcile", i)
		}
		key := string(rule.Condition) + "\x00" + rule.Capability
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("recovery rule %d: duplicate condition/capability", i)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// RecoveryDecision is the auditable result of policy classification.
type RecoveryDecision struct {
	Condition   RecoveryCondition `json:"condition"`
	Response    RecoveryResponse  `json:"response"`
	Attempt     int               `json:"attempt"`
	MaxAttempts int               `json:"max_attempts,omitempty"`
	Reason      string            `json:"reason"`
}

// DecideRecovery returns the signed override or the SDK's safe default. The
// caller supplies the already-classified condition and current attempt count.
func DecideRecovery(p RecoveryPolicy, a Action, condition RecoveryCondition, attempt int) RecoveryDecision {
	for _, rule := range p.Rules {
		if rule.Condition == condition && (rule.Capability == "" || rule.Capability == a.Capability()) {
			response := rule.Response
			if rule.MaxAttempts > 0 && attempt >= rule.MaxAttempts && (response == RecoveryRetry || response == RecoveryReconcile) {
				response = RecoveryEscalate
			}
			return RecoveryDecision{Condition: condition, Response: response, Attempt: attempt,
				MaxAttempts: rule.MaxAttempts, Reason: "mandate_policy"}
		}
	}
	response, maxAttempts := defaultRecovery(a, condition)
	if maxAttempts > 0 && attempt >= maxAttempts && (response == RecoveryRetry || response == RecoveryReconcile) {
		response = RecoveryEscalate
	}
	return RecoveryDecision{Condition: condition, Response: response, Attempt: attempt, MaxAttempts: maxAttempts, Reason: "safe_default"}
}

func defaultRecovery(a Action, condition RecoveryCondition) (RecoveryResponse, int) {
	switch condition {
	case RecoveryTemporaryDenial:
		return RecoveryRetry, 3
	case RecoverySecurityViolation:
		return RecoveryEscalate, 1
	case RecoveryIndeterminate:
		if a.Effect == EffectRead {
			return RecoveryRetry, 3
		}
		return RecoveryReconcile, 2
	case RecoveryVerificationRefute:
		return RecoveryReplan, 0
	case RecoveryVerificationUnknown:
		return RecoveryEscalate, 1
	case RecoveryDefinitiveFailure:
		if a.Effect == EffectRead {
			return RecoveryRetry, 3
		}
		return RecoveryReplan, 0
	default:
		return RecoveryAbort, 0
	}
}

func (c RecoveryCondition) valid() bool {
	switch c {
	case RecoveryTemporaryDenial, RecoveryDefinitiveFailure, RecoveryIndeterminate,
		RecoveryVerificationRefute, RecoveryVerificationUnknown, RecoverySecurityViolation:
		return true
	}
	return false
}

func (r RecoveryResponse) valid() bool {
	switch r {
	case RecoveryRetry, RecoveryReconcile, RecoveryReplan, RecoveryEscalate, RecoveryAbort:
		return true
	}
	return false
}
