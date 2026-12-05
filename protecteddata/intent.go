package protecteddata

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"time"
)

// Sink is where a disclosed value is going. It is a closed set because each sink
// has its own canonical destination form and its own per-kind policy. The
// destination string means different things per sink, so the sink must be known
// to check it.
type Sink string

const (
	// SinkBrowserField fills a value into a form field on a web page. The
	// destination is the frame origin; the field is the element handle plus its
	// semantic role.
	SinkBrowserField Sink = "browser_field"
	// SinkPhoneCounterparty speaks or sends a value to the other party on a call.
	// The destination is the E.164 number. Only last4 and exists projections are
	// supported; a full secret over voice pauses to the user.
	SinkPhoneCounterparty Sink = "phone_counterparty"
	// SinkAPIField places a value into an outbound API or email field. The
	// destination is the API host or recipient address.
	SinkAPIField Sink = "api_field"
	// SinkUpload streams a protected blob to a sink. The destination is the
	// upload target.
	SinkUpload Sink = "upload"
	// SinkPayment settles a purchase with a payment instrument. The destination
	// is the merchant host the purchase is with. It is the only sink a
	// [KindPaymentInstrument] value may reach, and it is the only sink that
	// requires an [Allowance]: what is disclosed is a single-use credential
	// scoped to one checkout, so the purchase has to be named before the
	// disclosure can be judged.
	SinkPayment Sink = "payment"
)

// Valid reports whether s is a member of the closed set of sinks. It is the
// exported form of the internal check, for callers outside this package that
// validate a sink before recording policy against it.
func (s Sink) Valid() bool { return s.valid() }

// valid reports whether s is a member of the closed set.
func (s Sink) valid() bool {
	switch s {
	case SinkBrowserField, SinkPhoneCounterparty, SinkAPIField, SinkUpload, SinkPayment:
		return true
	default:
		return false
	}
}

// DisclosureIntent is one request to disclose one value, to one destination, in
// one projection, for one child operation. It is the input to the broker's
// authorize step and the material the attempt key is built from. Every field is
// a reference or a policy choice. It holds no plaintext, so it is safe to store
// as jsonb and to record in the audit trail.
type DisclosureIntent struct {
	// ValueID is the immutable protected value version being disclosed. The
	// runtime resolves the model's alias to this id before building the intent;
	// the model never sees it.
	ValueID string `json:"value_id"`
	// MandateID and TaskID scope the disclosure. The broker derives them from the
	// parent operation and checks them against the value's subject.
	MandateID string `json:"mandate_id"`
	TaskID    string `json:"task_id"`
	// ParentOperationID is the model-proposed action that caused this disclosure.
	// The broker derives scope from it.
	ParentOperationID string `json:"parent_operation_id"`
	// ChildOperationID is the specific disclosure operation. It makes the attempt
	// idempotent: a crash replay of the same child operation rematerializes the
	// same plaintext; a different child operation needs its own authorization.
	ChildOperationID string `json:"child_operation_id"`
	// Capability is the capability whose action drives the sink.
	Capability string `json:"capability"`
	// Sink is where the value is going.
	Sink Sink `json:"sink"`
	// Destination is the canonical, verified sink address: a frame origin, an
	// E.164 number, or an API host. It is the only source of the reader set on a
	// protected param. The model may propose it, but only broker policy sets it.
	Destination string `json:"destination"`
	// Field names the exact slot at the destination: a browser element handle
	// plus semantic role, or an API field name.
	Field string `json:"field"`
	// Projection is the derived form to disclose.
	Projection Projection `json:"projection"`
	// Allowance binds a payment disclosure to one purchase: an amount ceiling, a
	// currency, a merchant, a checkout session, and an expiry. It is required for
	// [SinkPayment] and forbidden everywhere else, because it is the only thing
	// that makes a payment credential safe to hand over. It is part of the
	// attempt key, so an authorization to pay one merchant one amount cannot be
	// replayed for a different one.
	Allowance *Allowance `json:"allowance,omitempty"`
}

// AttemptKey is the idempotency key for a disclosure attempt. Two intents with
// the same key are the same attempt and must return the same plaintext, so a
// crash replay is safe. The key deliberately excludes mandate, task, and parent
// operation: what makes an attempt "the same" is the exact value, sink, field,
// destination, projection, child operation, and, for a payment, the purchase its
// allowance names. Nothing else.
type AttemptKey string

// AttemptKey derives the idempotency key from the intent. It hashes the fields
// that define a unique attempt: the six that identify the disclosure, plus the
// allowance when the disclosure is a payment. Folding the allowance in means a
// replay that changes the amount, currency, merchant, checkout session, or
// expiry is a different attempt needing its own authorization, rather than a
// free ride on the one the person approved.
//
// Each field is length-prefixed before hashing, so no field's contents can be
// shifted into another field's slot to forge a collision (for example "a" + "bc"
// cannot equal "ab" + "c").
func (i DisclosureIntent) AttemptKey() AttemptKey {
	fields := []string{
		i.ChildOperationID,
		i.ValueID,
		i.Capability,
		i.Field,
		i.Destination,
		string(i.Projection),
	}
	if a := i.Allowance; a != nil {
		fields = append(fields,
			string(a.Reason),
			strconv.FormatInt(a.MaxAmount, 10),
			a.Currency,
			a.CheckoutSessionID,
			a.MerchantID,
			a.ExpiresAt.UTC().Format(time.RFC3339Nano),
		)
	}

	h := sha256.New()
	for _, field := range fields {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(field)))
		h.Write(n[:])
		h.Write([]byte(field))
	}
	return AttemptKey(hex.EncodeToString(h.Sum(nil)))
}

// DisclosureStatus is the state of a disclosure authorization or attempt in the
// audit trail. Authorizations move requested to authorized/denied/expired.
// Attempts move requested to materialized to delivered, or to failed.
type DisclosureStatus string

const (
	// StatusRequested: the disclosure has been asked for, not yet decided.
	StatusRequested DisclosureStatus = "requested"
	// StatusAuthorized: policy allowed the disclosure.
	StatusAuthorized DisclosureStatus = "authorized"
	// StatusDenied: policy refused the disclosure.
	StatusDenied DisclosureStatus = "denied"
	// StatusExpired: the authorization aged out before it was used.
	StatusExpired DisclosureStatus = "expired"
	// StatusMaterialized: the broker decrypted the value for the attempt.
	StatusMaterialized DisclosureStatus = "materialized"
	// StatusDelivered: the sink confirmed it consumed the value.
	StatusDelivered DisclosureStatus = "delivered"
	// StatusDeliveryUnknown: the sink call returned without a clear result, so
	// the delivery outcome is unknown and must not be retried blindly.
	StatusDeliveryUnknown DisclosureStatus = "delivery_unknown"
	// StatusFailed: materialization or delivery errored. Retryable under the same
	// attempt key.
	StatusFailed DisclosureStatus = "failed"
)

// Authorization is an immutable decision to allow or refuse one intent. It is
// never reused: a later intent for the same slot and destination gets its own
// authorization, auto-decided by the standing consent rule. Durability lives in
// consent rules, not here. That is why a browser prompt 31 minutes into a run,
// or an approval 3 hours later, still resolves: each disclosure gets a fresh
// authorization that the rule decides.
type Authorization struct {
	// ID is the authorization id (auth_...).
	ID string `json:"id"`
	// Intent is the exact intent this decision covers.
	Intent DisclosureIntent `json:"intent"`
	// Status is the ruling: authorized, denied, or expired.
	Status DisclosureStatus `json:"status"`
	// DecidedBy names what made the decision: "consent_rule:<id>",
	// "approval:<id>", or "policy_default".
	DecidedBy string `json:"decided_by"`
	// Reason is a short, non-sensitive explanation for the audit trail.
	Reason string `json:"reason"`
	// ExpiresAt is when the authorization stops being usable. Zero means it does
	// not expire on its own.
	ExpiresAt time.Time `json:"expires_at"`
}

// Validate reports whether the intent is well formed enough to authorize. It
// checks the closed sets and that the projection is legal for the value's kind.
// It does not check scope or policy; the broker does that with the value on
// hand.
func (i DisclosureIntent) Validate(kind Kind) error {
	if i.ValueID == "" {
		return &InvalidError{What: "value_id", Value: ""}
	}
	if i.ChildOperationID == "" {
		return &InvalidError{What: "child_operation_id", Value: ""}
	}
	if !i.Sink.valid() {
		return &InvalidError{What: "sink", Value: string(i.Sink)}
	}
	if !projectionAllowed(kind, i.Projection) {
		return &InvalidError{What: "projection", Value: string(i.Projection)}
	}
	return i.validatePayment(kind)
}

// validatePayment enforces the two halves of the payment rule: a payment
// instrument may go nowhere but [SinkPayment], and [SinkPayment] carries nothing
// but a payment instrument.
//
// The first half is what keeps Shadway out of PCI DSS scope at execution time.
// A payment instrument here is a reference to a credential the PSP holds, so
// there is no card number to type into a checkout form or read down a phone
// line. An intent that asks for one is either a mistake or a compromised page
// trying to make the agent produce cardholder data, and both fail closed.
func (i DisclosureIntent) validatePayment(kind Kind) error {
	if kind == KindPaymentInstrument && i.Sink != SinkPayment {
		return &InvalidError{What: "sink for payment instrument", Value: string(i.Sink)}
	}
	if i.Sink == SinkPayment && kind != KindPaymentInstrument {
		return &InvalidError{What: "kind for payment sink", Value: string(kind)}
	}
	if i.Sink != SinkPayment {
		if i.Allowance != nil {
			return &InvalidError{What: "allowance on non-payment sink", Value: string(i.Sink)}
		}
		return nil
	}
	if i.Allowance == nil {
		return &InvalidError{What: "allowance", Value: ""}
	}
	return i.Allowance.Validate()
}
