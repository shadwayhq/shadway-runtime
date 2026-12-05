package ontology_test

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
)

func TestCompileSourcesEnterTheMandateAndTheTask(t *testing.T) {
	in := baseInput()
	in.Sources = []ontology.Source{
		{Name: "gmail", InstanceID: "src_gmail_1", Scope: source.Scope{Include: map[string][]string{"labels": {"UIC"}}}},
		{Name: "public_web", InstanceID: "src_public_web_org_acme"},
	}
	out := mustCompile(t, in)

	if len(out.Mandate.Sources) != 2 || out.Mandate.Sources[0].SourceInstanceID != "src_gmail_1" ||
		out.Mandate.Sources[0].Scope.Include["labels"][0] != "UIC" {
		t.Errorf("mandate sources = %+v", out.Mandate.Sources)
	}
	if len(out.Task.SourceGrants) != 2 || out.Task.SourceGrants[1].SourceInstanceID != "src_public_web_org_acme" {
		t.Errorf("task source grants = %+v", out.Task.SourceGrants)
	}
}

func TestCompileRejectsDuplicateSources(t *testing.T) {
	in := baseInput()
	in.Sources = []ontology.Source{
		{Name: "gmail", InstanceID: "src_gmail_1"},
		{Name: "src_gmail_1", InstanceID: "src_gmail_1"},
	}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.sources")
}
