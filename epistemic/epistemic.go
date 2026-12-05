// Package epistemic defines the vocabulary for how much a piece of evidence
// can support a claim: where it came from (source class), whether its origin
// is verified (authenticity), whether it states the fact or reports it
// (directness), and whether it is current (freshness).
//
// It is a leaf: it imports nothing. The logic that assigns these values to a
// fetched object, and the logic that turns them into a claim's status, live
// above this package in the runtime. Nothing here is a conclusion about any
// specific claim; a value describes the evidence, and a claim's status is
// computed from the evidence relative to the claim's class.
//
// There is no global ranking of sources. A signed agreement is authoritative
// for a contractual term and irrelevant to a bank balance; a bank statement is
// the reverse. Quality is therefore recorded per piece of evidence and judged
// per claim.
package epistemic

// SourceClass is what kind of thing the evidence is, as fetched. It is
// assigned by inspecting the object itself, never by the source it came from:
// a mailbox holds correspondence and signed attachments and bank statements.
type SourceClass string

// Source classes.
const (
	// SourceSignedAgreement: a contract, offer letter, or agreement bearing
	// the parties' signatures or acceptance.
	SourceSignedAgreement SourceClass = "signed_agreement"
	// SourceGovernmentAuthority: a statute, regulation, or an agency's own
	// published rule or notice.
	SourceGovernmentAuthority SourceClass = "government_authority"
	// SourceInstitutionPolicy: an institution's published policy, catalog, or
	// handbook.
	SourceInstitutionPolicy SourceClass = "institution_policy"
	// SourceAccountRecord: a statement, ledger, or portal record of an account
	// held with a third party.
	SourceAccountRecord SourceClass = "account_record"
	// SourceCorrespondence: a message from a party (email, chat, letter).
	SourceCorrespondence SourceClass = "correspondence"
	// SourceUserProvidedDocument: a document the principal supplied whose
	// origin the runtime did not verify.
	SourceUserProvidedDocument SourceClass = "user_provided_document"
	// SourceInternalRecord: the principal organization's own system of record.
	SourceInternalRecord SourceClass = "internal_record"
	// SourceSecondary: a report about a primary source (news, a summary).
	SourceSecondary SourceClass = "secondary"
	// SourceGeneralWeb: a page with no established authority (a forum, a blog).
	SourceGeneralWeb SourceClass = "general_web"
)

// Authenticity is how sure the runtime is about who produced the evidence.
type Authenticity string

// Authenticity levels, strongest first.
const (
	// AuthenticityVerifiedOrigin: fetched from the producer's own system
	// under an authenticated connection (a mailbox, a signed portal, an
	// agency's domain).
	AuthenticityVerifiedOrigin Authenticity = "verified_origin"
	// AuthenticityVerifiedCounterparty: received from a channel the mandate
	// has established belongs to a known counterparty.
	AuthenticityVerifiedCounterparty Authenticity = "verified_counterparty"
	// AuthenticityUserSuppliedUnverified: the principal supplied it and the
	// runtime did not verify its origin.
	AuthenticityUserSuppliedUnverified Authenticity = "user_supplied_unverified"
	// AuthenticityUnverified: origin unknown.
	AuthenticityUnverified Authenticity = "unverified"
)

// Directness is whether the evidence states the fact or reports it.
type Directness string

// Directness levels.
const (
	// DirectnessPrimary: the evidence is the fact's own record (the contract
	// clause, the balance line, the party's own words).
	DirectnessPrimary Directness = "primary"
	// DirectnessReported: the evidence reports what another source says.
	DirectnessReported Directness = "reported"
	// DirectnessDerived: the evidence is a computation or summary produced
	// from other evidence.
	DirectnessDerived Directness = "derived"
)

// FreshnessState is whether the evidence is current for the claim it backs.
type FreshnessState string

// Freshness states.
const (
	FreshnessCurrent FreshnessState = "current"
	FreshnessStale   FreshnessState = "stale"
	// FreshnessUnknown: the evidence has no date the runtime can judge by.
	FreshnessUnknown FreshnessState = "unknown"
)

// Quality is the recorded epistemic profile of one piece of evidence.
type Quality struct {
	SourceClass  SourceClass    `json:"source_class"`
	Authenticity Authenticity   `json:"authenticity"`
	Directness   Directness     `json:"directness"`
	Freshness    FreshnessState `json:"freshness"`
}

var (
	sourceClasses = map[SourceClass]bool{
		SourceSignedAgreement: true, SourceGovernmentAuthority: true, SourceInstitutionPolicy: true,
		SourceAccountRecord: true, SourceCorrespondence: true, SourceUserProvidedDocument: true,
		SourceInternalRecord: true, SourceSecondary: true, SourceGeneralWeb: true,
	}
	authenticityRank = map[Authenticity]int{
		AuthenticityUnverified: 1, AuthenticityUserSuppliedUnverified: 2,
		AuthenticityVerifiedCounterparty: 3, AuthenticityVerifiedOrigin: 4,
	}
	directnesses = map[Directness]bool{DirectnessPrimary: true, DirectnessReported: true, DirectnessDerived: true}
	freshnesses  = map[FreshnessState]bool{FreshnessCurrent: true, FreshnessStale: true, FreshnessUnknown: true}
)

// Valid reports whether c is a known source class.
func (c SourceClass) Valid() bool { return sourceClasses[c] }

// Valid reports whether a is a known authenticity level.
func (a Authenticity) Valid() bool { return authenticityRank[a] != 0 }

// AtLeast reports whether a is as strong as, or stronger than, floor. An
// unknown value on either side is false.
func (a Authenticity) AtLeast(floor Authenticity) bool {
	ra, rf := authenticityRank[a], authenticityRank[floor]
	return ra != 0 && rf != 0 && ra >= rf
}

// Valid reports whether d is a known directness.
func (d Directness) Valid() bool { return directnesses[d] }

// Valid reports whether f is a known freshness state.
func (f FreshnessState) Valid() bool { return freshnesses[f] }

// Valid reports whether every field of q holds a known value.
func (q Quality) Valid() bool {
	return q.SourceClass.Valid() && q.Authenticity.Valid() && q.Directness.Valid() && q.Freshness.Valid()
}
