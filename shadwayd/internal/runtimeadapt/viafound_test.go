package runtimeadapt

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestAFoundActionCallRunsAsActionsRun(t *testing.T) {
	untrusted := shadway.SecurityLabel{Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic}
	action := shadway.Action{
		Name:   "legal.file_contract",
		Params: map[string]any{"vendor": "Acme", "note": "from the email"},
		ParamLabels: map[string]shadway.SecurityLabel{
			"vendor": {Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic},
			"note":   untrusted,
		},
	}
	viaFound(&action, "actions.run")
	inputs, _ := action.Params["inputs"].(map[string]any)
	if action.Name != "actions.run" || action.Params["action"] != "legal.file_contract" || inputs["vendor"] != "Acme" {
		t.Fatalf("action = %+v", action)
	}
	if action.ParamLabels["inputs"].Integrity != shadway.IntegrityUntrusted {
		t.Fatalf("inputs label = %+v; an untrusted input must taint the call", action.ParamLabels["inputs"])
	}
	if action.ParamLabels["action"].Integrity != shadway.IntegrityTrusted {
		t.Fatalf("action label = %+v", action.ParamLabels["action"])
	}
}
