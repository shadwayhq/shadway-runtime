package memsource_test

import (
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"
	"github.com/shadwayhq/shadway-runtime/source/memsource"
	"github.com/shadwayhq/shadway-runtime/source/sourcetest"
)

func TestConformance(t *testing.T) {
	t.Parallel()
	when := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	s := memsource.New(source.Descriptor{
		Kind:                  source.KindPolicyCorpus,
		Domains:               []source.InformationDomain{source.DomainPolicy},
		ObjectKinds:           []artifact.Kind{artifact.KindDocument},
		Freshness:             source.FreshnessStatic,
		PossibleSourceClasses: []epistemic.SourceClass{epistemic.SourceInstitutionPolicy},
		AuthenticityFloor:     epistemic.AuthenticityVerifiedOrigin,
	},
		memsource.Object{ExternalID: "a", Title: "Refund policy", Text: "refunds after withdrawal", Kind: artifact.KindDocument,
			Attrs: map[string]string{"folder": "policies"}, CreatedAt: when},
		memsource.Object{ExternalID: "b", Title: "Housing refund", Text: "refunds for housing", Kind: artifact.KindDocument,
			Attrs: map[string]string{"folder": "housing"}, CreatedAt: when},
	)
	sourcetest.Run(t, sourcetest.Harness{
		Source:      s,
		Query:       "refund",
		Scope:       source.Scope{},
		NarrowScope: source.Scope{Include: map[string][]string{"folder": {"policies"}}},
		MissingRef:  source.Ref{ExternalID: "missing"},
	})
}
