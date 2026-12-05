package audit

import (
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/docs"
)

// actionPattern mirrors the audit_events.action check constraint, so a bad
// name fails here instead of as a dropped row in production.
var actionPattern = regexp.MustCompile(`^[a-z_]+(\.[a-z_]+)+$`)

// TestEveryMutationIsAudited keeps the audit log complete as the contract
// grows: a new POST, PUT, PATCH, or DELETE must get an action or an explicit
// reason to skip it. It checks contract → table only, so the table may name
// operations that have not shipped yet.
func TestEveryMutationIsAudited(t *testing.T) {
	ops, err := MutatingOperations(docs.Spec())
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) == 0 {
		t.Fatal("the contract has no mutating operations")
	}
	for _, op := range ops {
		_, mapped := actions[op.OperationID]
		_, skip := skipped[op.OperationID]
		switch {
		case mapped && skip:
			t.Errorf("%s (%s %s) is both audited and skipped", op.OperationID, op.Method, op.Path)
		case !mapped && !skip:
			t.Errorf("%s (%s %s) is neither audited nor skipped; add it to actions or skipped in internal/audit/actions.go",
				op.OperationID, op.Method, op.Path)
		}
	}
}

func TestActionNamesAreWellFormedAndUnique(t *testing.T) {
	seen := make(map[string]string, len(actions))
	for opID, e := range actions {
		if !actionPattern.MatchString(e.Action) {
			t.Errorf("%s: action %q does not match %s", opID, e.Action, actionPattern)
		}
		if e.TargetType == "" {
			t.Errorf("%s: no target type", opID)
		}
		if prev, dup := seen[e.Action]; dup {
			t.Errorf("action %q is used by both %s and %s", e.Action, prev, opID)
		}
		seen[e.Action] = opID
	}
}

func TestRoutesMatch(t *testing.T) {
	routes, err := NewRoutes(docs.Spec())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		method     string
		path       string
		wantOK     bool
		wantOp     string
		wantParams []Param
	}{
		{name: "collection create", method: "POST", path: "/v1/api_keys", wantOK: true, wantOp: "createApiKey"},
		{
			name: "command on an id", method: "POST", path: "/v1/api_keys/ak_01K2GXF7B8M9N0P1Q2R3STUVW4/revoke", wantOK: true,
			wantOp: "revokeApiKey", wantParams: []Param{{Name: "api_key_id", Value: "ak_01K2GXF7B8M9N0P1Q2R3STUVW4"}},
		},
		{name: "literal beats wildcard", method: "POST", path: "/v1/addons/sms/sending_number", wantOK: true, wantOp: "setSMSSendingNumber"},
		{
			name: "delete", method: "DELETE", path: "/v1/webhook_endpoints/we_1", wantOK: true,
			wantOp: "deleteWebhookEndpoint", wantParams: []Param{{Name: "webhook_endpoint_id", Value: "we_1"}},
		},
		{name: "read is never matched", method: "GET", path: "/v1/api_keys"},
		{name: "unknown path", method: "POST", path: "/v1/nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			route, ok := routes.Match(httptest.NewRequest(tc.method, tc.path, nil))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if route.OperationID != tc.wantOp {
				t.Errorf("operation = %q, want %q", route.OperationID, tc.wantOp)
			}
			if !slices.Equal(route.Params, tc.wantParams) {
				t.Errorf("params = %v, want %v", route.Params, tc.wantParams)
			}
		})
	}
}

func TestTargetID(t *testing.T) {
	cases := []struct {
		name  string
		entry Entry
		route Route
		body  string
		want  string
	}{
		{name: "path parameter wins", entry: actions["revokeApiKey"], route: Route{Params: []Param{{Name: "api_key_id", Value: "ak_1"}}}, body: `{"id":"other"}`, want: "ak_1"},
		{name: "top-level response id", entry: actions["createMandate"], body: `{"id":"mnd_1","object":"mandate"}`, want: "mnd_1"},
		{name: "nested response id", entry: actions["createApiKey"], body: `{"api_key":{"id":"ak_2"},"secret":"sk_test_x"}`, want: "ak_2"},
		{name: "no body", entry: actions["updateModelPolicy"], want: ""},
		{name: "truncated body", entry: actions["createMandate"], body: `{"id":"mnd_1"`, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.entry.TargetID(tc.route, []byte(tc.body)); got != tc.want {
				t.Errorf("TargetID = %q, want %q", got, tc.want)
			}
		})
	}
}
