package epistemic

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
)

// TestClassify pins the classification rules: the object decides the class,
// the instance bounds authenticity and the possible classes, and a human
// upload is always user-provided and unverified.
func TestClassify(t *testing.T) {
	gmail := SourceHints{InstanceKind: "gmail", AuthenticityFloor: epistemic.AuthenticityVerifiedOrigin}
	web := SourceHints{
		InstanceKind: "public_web", AuthenticityFloor: epistemic.AuthenticityUnverified,
		VerifiedDomains: map[string]epistemic.SourceClass{
			"example.edu": epistemic.SourceInstitutionPolicy, "example.gov": epistemic.SourceGovernmentAuthority,
		},
		PossibleClasses: []epistemic.SourceClass{
			epistemic.SourceGeneralWeb, epistemic.SourceSecondary,
			epistemic.SourceInstitutionPolicy, epistemic.SourceGovernmentAuthority,
		},
	}
	cases := []struct {
		name  string
		o     Object
		h     SourceHints
		wantC epistemic.SourceClass
		wantA epistemic.Authenticity
		wantD epistemic.Directness
	}{
		{
			name:  "email message from an authenticated mailbox",
			o:     Object{Kind: artifact.KindEmailMessage, CreatedBy: "ingress"},
			h:     gmail,
			wantC: epistemic.SourceCorrespondence, wantA: epistemic.AuthenticityVerifiedOrigin, wantD: epistemic.DirectnessPrimary,
		},
		{
			name: "signed agreement attached to an email",
			o: Object{
				Kind: artifact.KindEmailAttachment, Filename: "S-STEM Scholarship Agreement.pdf",
				Text: "... Electronically signed by the recipient on 2025-08-14 ...", CreatedBy: "resolver",
			},
			h:     gmail,
			wantC: epistemic.SourceSignedAgreement, wantA: epistemic.AuthenticityVerifiedOrigin, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "agreement template without signatures is not signed",
			o:     Object{Kind: artifact.KindEmailAttachment, Filename: "Registration Agreement.pdf", Text: "Please review the terms below.", CreatedBy: "resolver"},
			h:     gmail,
			wantC: epistemic.SourceCorrespondence, wantA: epistemic.AuthenticityVerifiedOrigin, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "bursar statement",
			o:     Object{Kind: artifact.KindEmailAttachment, Filename: "Account Statement Aug 2026.pdf", CreatedBy: "resolver"},
			h:     gmail,
			wantC: epistemic.SourceAccountRecord, wantA: epistemic.AuthenticityVerifiedOrigin, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "policy page on a verified institution domain",
			o:     Object{Kind: artifact.KindWebPage, URI: "https://www.example.edu/registrar/withdrawal-policy", CreatedBy: "resolver"},
			h:     web,
			wantC: epistemic.SourceInstitutionPolicy, wantA: epistemic.AuthenticityVerifiedOrigin, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "agency page on a verified government domain",
			o:     Object{Kind: artifact.KindWebPage, URI: "https://example.gov/s-stem/faq", CreatedBy: "resolver"},
			h:     web,
			wantC: epistemic.SourceGovernmentAuthority, wantA: epistemic.AuthenticityVerifiedOrigin, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "forum page",
			o:     Object{Kind: artifact.KindWebPage, URI: "https://reddit.com/r/uic/comments/x", CreatedBy: "resolver"},
			h:     web,
			wantC: epistemic.SourceGeneralWeb, wantA: epistemic.AuthenticityUnverified, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "human upload of an agreement is still user-provided",
			o:     Object{Kind: artifact.KindDocument, Filename: "offer letter.pdf", Text: "signed by", CreatedBy: "human"},
			h:     SourceHints{InstanceKind: "human"},
			wantC: epistemic.SourceUserProvidedDocument, wantA: epistemic.AuthenticityUserSuppliedUnverified, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "instance that cannot yield the class falls to its weakest possible class",
			o:     Object{Kind: artifact.KindDocument, Filename: "contract.pdf", Text: "signature", CreatedBy: "resolver"},
			h:     SourceHints{InstanceKind: "public_web", PossibleClasses: []epistemic.SourceClass{epistemic.SourceSecondary, epistemic.SourceGeneralWeb}},
			wantC: epistemic.SourceGeneralWeb, wantA: epistemic.AuthenticityUnverified, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "verified counterparty raises an unverified channel",
			o:     Object{Kind: artifact.KindChatMessage, CreatedBy: "ingress", CounterpartyVerified: true},
			h:     SourceHints{InstanceKind: "slack", AuthenticityFloor: epistemic.AuthenticityUnverified},
			wantC: epistemic.SourceCorrespondence, wantA: epistemic.AuthenticityVerifiedCounterparty, wantD: epistemic.DirectnessPrimary,
		},
		{
			name:  "call transcript is reported, not primary",
			o:     Object{Kind: artifact.KindTranscript, CreatedBy: "ingress"},
			h:     SourceHints{InstanceKind: "phone", AuthenticityFloor: epistemic.AuthenticityVerifiedOrigin},
			wantC: epistemic.SourceCorrespondence, wantA: epistemic.AuthenticityVerifiedOrigin, wantD: epistemic.DirectnessReported,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(tc.o, tc.h)
			if got.SourceClass != tc.wantC || got.Authenticity != tc.wantA || got.Directness != tc.wantD {
				t.Fatalf("Classify = %+v; want class %s authenticity %s directness %s", got, tc.wantC, tc.wantA, tc.wantD)
			}
			if !got.Valid() {
				t.Fatalf("Classify produced an invalid quality: %+v", got)
			}
		})
	}
}

// TestOriginGroup pins that corroboration counts origins: one party is one
// group across its messages, one host is one group across its pages, and
// distinct objects are distinct groups.
func TestOriginGroup(t *testing.T) {
	msg := Object{Kind: artifact.KindEmailMessage}
	if a, b := OriginGroup(msg, "h1", "cpt_1", "m1"), OriginGroup(msg, "h2", "cpt_1", "m2"); a != b {
		t.Fatalf("two messages from one party: %s != %s", a, b)
	}
	if a, b := OriginGroup(msg, "h1", "", "m1"), OriginGroup(msg, "h2", "", "m2"); a == b {
		t.Fatalf("two messages from unknown parties share a group: %s", a)
	}
	page := Object{Kind: artifact.KindWebPage, URI: "https://www.example.edu/a"}
	page2 := Object{Kind: artifact.KindWebPage, URI: "https://example.edu/b"}
	if a, b := OriginGroup(page, "h1", "", ""), OriginGroup(page2, "h2", "", ""); a != b {
		t.Fatalf("two pages on one host: %s != %s", a, b)
	}
	doc := Object{Kind: artifact.KindDocument}
	if a, b := OriginGroup(doc, "h1", "", ""), OriginGroup(doc, "h2", "", ""); a == b {
		t.Fatalf("two documents share a group: %s", a)
	}
}
