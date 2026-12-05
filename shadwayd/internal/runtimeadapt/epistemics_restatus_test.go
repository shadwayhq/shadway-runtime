package runtimeadapt

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	epivocab "github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestLabelForClassification pins the four-level source classification onto the
// runtime's three confidentiality levels: internal and confidential both stay
// private, restricted carries its audience as readers, and every label is
// untrusted because resolved evidence is external content.
func TestLabelForClassification(t *testing.T) {
	cases := []struct {
		name       string
		class      artifact.Classification
		audience   []string
		wantConf   shadway.Confidentiality
		wantReader []string
	}{
		{"public", artifact.ClassificationPublic, nil, shadway.ConfidentialityPublic, nil},
		{"internal", artifact.ClassificationInternal, nil, shadway.ConfidentialityPrivate, nil},
		{"confidential", artifact.ClassificationConfidential, nil, shadway.ConfidentialityPrivate, nil},
		{"restricted", artifact.ClassificationRestricted, []string{"nsf", "uic"}, shadway.ConfidentialityRestricted, []string{"nsf", "uic"}},
		{"unknown fails closed to private", artifact.Classification("bogus"), nil, shadway.ConfidentialityPrivate, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := labelForClassification(tc.class, tc.audience)
			if got.Confidentiality != tc.wantConf {
				t.Errorf("confidentiality = %q, want %q", got.Confidentiality, tc.wantConf)
			}
			if got.Integrity != shadway.IntegrityUntrusted {
				t.Errorf("integrity = %q, want untrusted", got.Integrity)
			}
			if len(got.Readers) != len(tc.wantReader) {
				t.Fatalf("readers = %v, want %v", got.Readers, tc.wantReader)
			}
			for i, r := range tc.wantReader {
				if got.Readers[i] != r {
					t.Errorf("reader[%d] = %q, want %q", i, got.Readers[i], r)
				}
			}
		})
	}
}

// TestJoinSecurity proves an assertion inherits the most restrictive
// confidentiality of what backs it: a public support beside an internal one
// yields private, and no supports yields the fail-closed zero label.
func TestJoinSecurity(t *testing.T) {
	ref := func(c artifact.Classification, audience ...string) shadway.EvidenceRef {
		return shadway.EvidenceRef{Security: artifact.SourceSecurity{Classification: c, Audience: audience}}
	}
	cases := []struct {
		name     string
		supports []shadway.EvidenceRef
		wantConf shadway.Confidentiality
	}{
		{"no supports is private", nil, shadway.ConfidentialityPrivate},
		{"all public stays public", []shadway.EvidenceRef{ref(artifact.ClassificationPublic), ref(artifact.ClassificationPublic)}, shadway.ConfidentialityPublic},
		{"public and internal drops to private", []shadway.EvidenceRef{ref(artifact.ClassificationPublic), ref(artifact.ClassificationInternal)}, shadway.ConfidentialityPrivate},
		{"restricted beside public stays restricted", []shadway.EvidenceRef{ref(artifact.ClassificationPublic), ref(artifact.ClassificationRestricted, "nsf")}, shadway.ConfidentialityRestricted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := joinSecurity(tc.supports); got.Confidentiality != tc.wantConf {
				t.Errorf("confidentiality = %q, want %q", got.Confidentiality, tc.wantConf)
			}
		})
	}
}

// TestHintsFor maps a catalogued instance's descriptor onto Classify's hints,
// and returns empty hints for an instance the catalog does not hold — so an
// object is never assigned an authority its instance never vouched for.
func TestHintsFor(t *testing.T) {
	instances := map[string]storage.SourceInstance{
		"src_public_web_org1": {Instance: source.Instance{
			ID:   "src_public_web_org1",
			Kind: source.KindPublicWeb,
			Descriptor: source.Descriptor{
				AuthenticityFloor:     epivocab.AuthenticityUnverified,
				PossibleSourceClasses: nil,
			},
		}},
	}

	got := hintsFor(instances, "src_public_web_org1")
	if got.InstanceKind != string(source.KindPublicWeb) {
		t.Errorf("instance kind = %q, want %q", got.InstanceKind, source.KindPublicWeb)
	}

	empty := hintsFor(instances, "src_missing")
	if empty.InstanceKind != "" || empty.AuthenticityFloor != "" || len(empty.PossibleClasses) != 0 {
		t.Errorf("missing instance yielded non-empty hints: %+v", empty)
	}
}
