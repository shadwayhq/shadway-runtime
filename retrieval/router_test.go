package retrieval

import (
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"
)

func TestPlan(t *testing.T) {
	t.Parallel()
	catalog := []source.Instance{
		{ID: "src_web", Status: source.StatusActive, Descriptor: source.Descriptor{
			Kind: source.KindPublicWeb, Modes: source.Modes{Search: true},
			Domains:               []source.InformationDomain{source.DomainPublic, source.DomainRegulation, source.DomainPolicy},
			ObjectKinds:           []artifact.Kind{artifact.KindWebPage},
			PossibleSourceClasses: []epistemic.SourceClass{epistemic.SourceGeneralWeb, epistemic.SourceGovernmentAuthority, epistemic.SourceInstitutionPolicy},
		}},
		{ID: "src_gmail", Status: source.StatusActive, Descriptor: source.Descriptor{
			Kind: source.KindGmail, Modes: source.Modes{Search: true},
			Domains:     []source.InformationDomain{source.DomainCorrespondence, source.DomainAgreements},
			ObjectKinds: []artifact.Kind{artifact.KindEmailMessage, artifact.KindEmailAttachment},
		}},
		{ID: "src_disabled", Status: source.StatusDisabled, Descriptor: source.Descriptor{
			Kind: source.KindGmail, Modes: source.Modes{Search: true},
			Domains: []source.InformationDomain{source.DomainCorrespondence},
		}},
		{ID: "src_uploads", Status: source.StatusActive, Descriptor: source.Descriptor{
			Kind: source.KindHuman, Domains: []source.InformationDomain{source.DomainAgreements},
		}},
	}

	needs := []Need{
		{ID: "n_agreement", Domains: []source.InformationDomain{source.DomainAgreements},
			RequiredClasses: []epistemic.SourceClass{epistemic.SourceSignedAgreement}},
		{ID: "n_policy", Domains: []source.InformationDomain{source.DomainPolicy}},
		{ID: "n_any"},
		{ID: "n_pdf", ObjectKinds: []artifact.Kind{artifact.KindImage}},
	}

	want := []Route{
		// The public web cannot yield the principal's signed agreement, and
		// the upload source is not searchable; only gmail remains.
		{NeedID: "n_agreement", SourceInstanceIDs: []string{"src_gmail"}},
		{NeedID: "n_policy", SourceInstanceIDs: []string{"src_web"}},
		{NeedID: "n_any", SourceInstanceIDs: []string{"src_gmail", "src_web"}},
		{NeedID: "n_pdf"},
	}
	got := Plan(needs, catalog)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Plan =\n%+v\nwant\n%+v", got, want)
	}

	// The catalog order must not change the routes.
	reversed := []source.Instance{catalog[3], catalog[2], catalog[1], catalog[0]}
	if again := Plan(needs, reversed); !reflect.DeepEqual(again, want) {
		t.Fatalf("Plan over a reordered catalog =\n%+v\nwant\n%+v", again, want)
	}
}
