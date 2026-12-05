// Package protecteddata is the vendor- and storage-neutral core of Shadway's
// protected-data plane: the types the SDK and the hosted runtime share to name a
// sensitive value, decide how it may be projected, and carry its plaintext
// across the one boundary allowed to hold it.
//
// The rule: the model reasons over task-scoped aliases and approved projections.
// Plaintext exists only inside the disclosure broker and the exact authorized
// sink. Every durable or model-visible surface carries a reference, never the
// value. This package holds no keys, no ciphertext, and no database access.
// Those live in the hosted protectedstore package. What lives here is the shared
// vocabulary and the [Plaintext] wrapper, whose whole job is to be impossible to
// serialize by accident.
package protecteddata

// Kind names what a protected value is. It drives the default policy: how the
// value may be projected, whether the model may ever see a derived form, and
// which sinks are legitimate. A capability author names the kind and inherits
// sane handling instead of restating a policy on every field.
type Kind string

const (
	// KindSSN is a U.S. Social Security number. Execution-only: the model never
	// sees the full value; last4 is the widest routine projection.
	KindSSN Kind = "ssn"
	// KindGovID is a government identity document number (passport, driver's
	// license, national ID). Execution-only.
	KindGovID Kind = "gov_id"
	// KindDOB is a date of birth. By default the model may see an age_gte
	// derivation, never the date itself.
	KindDOB Kind = "dob"
	// KindInsuranceMemberID is a health or dental insurance member or policy id.
	// A legitimate portal often needs it in full, so its full projection is
	// reusable once consent exists.
	KindInsuranceMemberID Kind = "insurance_member_id"
	// KindAccountNumber is a utility, loyalty, or bank account number.
	KindAccountNumber Kind = "account_number"
	// KindPassword is a stored login secret. Execution-only, never projected.
	KindPassword Kind = "password"
	// KindOTP is a one-time code. Never durable. It is a single-use disclosure.
	KindOTP Kind = "otp"
	// KindDocument is a protected file (an ID scan, an insurance card, a tax
	// form). Stored as a [ProtectedBlob], streamed to a sink, never loaded into
	// the model's context.
	KindDocument Kind = "document"
	// KindPaymentInstrument is an internal reference to a PSP-tokenized payment
	// method. Shadway never holds the PAN or CVV: capture refuses a card-shaped
	// value outright, which is what keeps Shadway outside the cardholder data
	// environment. The model sees only the brand and last4. Execution resolves
	// the reference to a single-use credential scoped by an [Allowance], and only
	// at [SinkPayment].
	KindPaymentInstrument Kind = "payment_instrument"
)

// DataClass groups kinds by how much protection they need, apart from the
// specific kind. It is the axis a per-tenant model or provider allow-list keys
// on.
type DataClass string

const (
	// ClassPersonal is PII that is sensitive but routinely shown to the model in
	// masked or whole form (a name, an address).
	ClassPersonal DataClass = "personal"
	// ClassSensitive is data the model must not hold (SSN, gov id, DOB).
	ClassSensitive DataClass = "sensitive"
	// ClassSecret is an authentication secret (password, OTP).
	ClassSecret DataClass = "secret"
	// ClassPayment is a payment instrument reference.
	ClassPayment DataClass = "payment"
)

// Exposure states how much of a value the model may ever hold. It answers a
// different question from [SecurityLabel], which governs who may receive the
// value. Exposure is about the model's own context; confidentiality is about a
// downstream sink.
type Exposure string

const (
	// ExposureModelVisible: the model may see the whole value.
	ExposureModelVisible Exposure = "model_visible"
	// ExposureMasked: the model may see a masked display (like •••• 4242), never
	// the whole value.
	ExposureMasked Exposure = "masked"
	// ExposureAliasOnly: the model sees only that the value is on file, by its
	// alias. Not even a masked form.
	ExposureAliasOnly Exposure = "alias_only"
	// ExposureExecutionOnly: the value reaches only the execution boundary. The
	// model never sees any form of it, masked or otherwise.
	ExposureExecutionOnly Exposure = "execution_only"
)

// Projection is the derived form of a value the broker discloses to a sink. It
// is the data-minimization primitive: an identity check needs last4, an age gate
// needs a boolean, and neither needs the whole secret.
type Projection string

const (
	// ProjectionFull discloses the whole value. It is the most guarded
	// projection. For most kinds it requires an explicit consent rule or approval.
	ProjectionFull Projection = "full"
	// ProjectionLast4 discloses the last four characters.
	ProjectionLast4 Projection = "last4"
	// ProjectionExists discloses only that the value is on file (a boolean).
	ProjectionExists Projection = "exists"
	// ProjectionAgeGTE discloses whether a date of birth means an age at or above
	// a threshold, never the date.
	ProjectionAgeGTE Projection = "age_gte"
	// ProjectionExpiry discloses a document's expiration date only.
	ProjectionExpiry Projection = "expiry"
	// ProjectionIssuer discloses a document's issuer or state only.
	ProjectionIssuer Projection = "issuer"
)

// valid reports whether k is a member of the closed set.
func (k Kind) valid() bool {
	switch k {
	case KindSSN, KindGovID, KindDOB, KindInsuranceMemberID, KindAccountNumber,
		KindPassword, KindOTP, KindDocument, KindPaymentInstrument:
		return true
	default:
		return false
	}
}
