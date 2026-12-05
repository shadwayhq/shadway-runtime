// Package epistemic holds the runtime logic that sits above the leaf
// vocabularies: assigning a quality profile to a fetched object, deriving its
// origin group, and writing evidence spans. It imports the leaves; the leaves
// never import it.
package epistemic

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
)

// SourceHints is what a source instance says about itself for
// classification. They bound the answer; they never decide it. The object
// is classified on its own content and kind, and the instance only supplies
// an authenticity floor and the set of classes it can possibly yield.
type SourceHints struct {
	// InstanceKind is the source kind ("gmail", "public_web", "human",
	// "policy_corpus"). It selects the default class when the object gives
	// no stronger signal.
	InstanceKind string
	// AuthenticityFloor is the weakest authenticity the instance vouches
	// for. An authenticated mailbox vouches for verified_origin of its own
	// messages; the public web vouches for nothing.
	AuthenticityFloor epistemic.Authenticity
	// PossibleClasses, when non-empty, is the set of classes the instance can
	// yield. A class the object looks like but the instance cannot yield is
	// not assigned.
	PossibleClasses []epistemic.SourceClass
	// VerifiedDomains are hostnames the deployment has established belong to
	// a government or institution authority, in lower case. A web page under
	// one of them classifies as that authority with verified origin.
	VerifiedDomains map[string]epistemic.SourceClass
}

// Object is the fetched thing being classified.
type Object struct {
	Kind      artifact.Kind
	MediaType string
	Filename  string
	URI       string
	// Text is the leading extracted text, used only for cheap signals such
	// as signature blocks. It is bounded by the caller.
	Text string
	// CreatedBy is who chose the span: resolver, planner, human, ingress.
	CreatedBy string
	// CounterpartyVerified is true when the object arrived over a channel
	// the mandate has established belongs to a known counterparty.
	CounterpartyVerified bool
}

// Classify assigns a quality profile to an object. It is a pure function of
// its inputs.
//
// Rules, in order: a human upload is a user-provided document; a page on a
// verified authority domain is that authority; an email message is
// correspondence; an attachment or document that reads as a signed agreement
// is a signed agreement; a statement-like document from an account system is
// an account record; an internal system object is an internal record; the
// public web is general web. Authenticity is the instance floor, raised to
// verified_counterparty when the channel is verified, and never above what
// the instance vouches for.
func Classify(o Object, h SourceHints) epistemic.Quality {
	q := epistemic.Quality{
		Directness: epistemic.DirectnessPrimary,
		Freshness:  epistemic.FreshnessUnknown,
	}
	q.Authenticity = h.AuthenticityFloor
	if !q.Authenticity.Valid() {
		q.Authenticity = epistemic.AuthenticityUnverified
	}

	switch {
	case o.CreatedBy == "human" || h.InstanceKind == "human":
		q.SourceClass = epistemic.SourceUserProvidedDocument
		q.Authenticity = epistemic.AuthenticityUserSuppliedUnverified
	case o.Kind == artifact.KindWebPage:
		q.SourceClass = epistemic.SourceGeneralWeb
		if class, ok := h.VerifiedDomains[hostOf(o.URI)]; ok {
			q.SourceClass = class
			q.Authenticity = epistemic.AuthenticityVerifiedOrigin
		}
	case o.Kind == artifact.KindEmailMessage || o.Kind == artifact.KindChatMessage:
		q.SourceClass = epistemic.SourceCorrespondence
		if o.CounterpartyVerified && !q.Authenticity.AtLeast(epistemic.AuthenticityVerifiedCounterparty) {
			q.Authenticity = epistemic.AuthenticityVerifiedCounterparty
		}
	case o.Kind == artifact.KindTranscript:
		q.SourceClass = epistemic.SourceCorrespondence
		q.Directness = epistemic.DirectnessReported
	case looksSigned(o):
		q.SourceClass = epistemic.SourceSignedAgreement
	case looksAccountRecord(o):
		q.SourceClass = epistemic.SourceAccountRecord
	case h.InstanceKind == "policy_corpus":
		q.SourceClass = epistemic.SourceInstitutionPolicy
	case h.InstanceKind == "structured_system" || o.Kind == artifact.KindStructuredRecord:
		q.SourceClass = epistemic.SourceInternalRecord
	case h.InstanceKind == "public_web":
		q.SourceClass = epistemic.SourceGeneralWeb
	default:
		// A document from a mailbox or a drive with no stronger signal is
		// correspondence-grade material: it was sent or filed by someone, and
		// nothing establishes it as an agreement, a policy, or a record.
		q.SourceClass = epistemic.SourceCorrespondence
	}

	if len(h.PossibleClasses) != 0 && !contains(h.PossibleClasses, q.SourceClass) {
		q.SourceClass = weakest(h.PossibleClasses)
	}
	if !q.Authenticity.AtLeast(h.AuthenticityFloor) && h.AuthenticityFloor.Valid() && q.SourceClass != epistemic.SourceUserProvidedDocument {
		q.Authenticity = h.AuthenticityFloor
	}
	return q
}

// OriginGroup identifies the independent origin of an object so corroboration
// counts origins, not copies. Correspondence groups by the sending party
// when known and by the message otherwise; web pages group by host; every
// other object groups by its own bytes.
func OriginGroup(o Object, sha256Hex, counterpartyID, externalID string) string {
	switch {
	case counterpartyID != "":
		return "party:" + counterpartyID
	case o.Kind == artifact.KindEmailMessage || o.Kind == artifact.KindChatMessage:
		if externalID != "" {
			return "message:" + externalID
		}
	case o.Kind == artifact.KindWebPage:
		if host := hostOf(o.URI); host != "" {
			return "host:" + host
		}
	}
	if sha256Hex != "" {
		return "object:" + sha256Hex
	}
	sum := sha256.Sum256([]byte(o.URI + "|" + o.Filename))
	return "object:" + hex.EncodeToString(sum[:])
}

func hostOf(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
}

// looksSigned reports whether a document carries the markers of an executed
// agreement: an agreement-like name and signature or acceptance language in
// its text. Both are required; a blank template has the name and not the
// signatures.
func looksSigned(o Object) bool {
	if o.Kind != artifact.KindDocument && o.Kind != artifact.KindEmailAttachment {
		return false
	}
	name := strings.ToLower(o.Filename)
	agreementName := false
	for _, w := range []string{"agreement", "contract", "offer", "terms", "acceptance", "award letter"} {
		if strings.Contains(name, w) {
			agreementName = true
			break
		}
	}
	text := strings.ToLower(o.Text)
	signed := false
	for _, w := range []string{"signature", "signed by", "/s/", "docusign", "electronically signed", "i accept", "accepted by"} {
		if strings.Contains(text, w) {
			signed = true
			break
		}
	}
	return agreementName && signed
}

// looksAccountRecord reports whether a document reads as a statement of an
// account: a statement-like name or balance and account-number language.
func looksAccountRecord(o Object) bool {
	if o.Kind != artifact.KindDocument && o.Kind != artifact.KindEmailAttachment && o.Kind != artifact.KindStructuredRecord {
		return false
	}
	name := strings.ToLower(o.Filename)
	for _, w := range []string{"statement", "invoice", "ledger", "bill", "receipt"} {
		if strings.Contains(name, w) {
			return true
		}
	}
	text := strings.ToLower(o.Text)
	return strings.Contains(text, "account number") && (strings.Contains(text, "balance") || strings.Contains(text, "amount due"))
}

func contains(set []epistemic.SourceClass, c epistemic.SourceClass) bool {
	return slices.Contains(set, c)
}

// weakest returns the least authoritative class in the set, so a mismatch
// between the object and the instance never assigns more authority than the
// instance can yield.
func weakest(set []epistemic.SourceClass) epistemic.SourceClass {
	order := []epistemic.SourceClass{
		epistemic.SourceGeneralWeb, epistemic.SourceSecondary, epistemic.SourceUserProvidedDocument,
		epistemic.SourceCorrespondence, epistemic.SourceInternalRecord, epistemic.SourceAccountRecord,
		epistemic.SourceInstitutionPolicy, epistemic.SourceGovernmentAuthority, epistemic.SourceSignedAgreement,
	}
	for _, c := range order {
		if contains(set, c) {
			return c
		}
	}
	return epistemic.SourceGeneralWeb
}
