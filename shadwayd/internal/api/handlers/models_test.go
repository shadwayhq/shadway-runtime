package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelcatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

type policyStore struct {
	policy *storage.ModelPolicy
}

func (s *policyStore) ModelPolicy(context.Context, string) (storage.ModelPolicy, error) {
	if s.policy == nil {
		return storage.ModelPolicy{}, storage.ErrNotFound
	}
	return *s.policy, nil
}

func (s *policyStore) PutModelPolicy(_ context.Context, _, _ string, p storage.ModelPolicy) (storage.ModelPolicy, error) {
	p.UpdatedAt = time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	s.policy = &p
	return p, nil
}

func (s *policyStore) ModelConnection(context.Context, string, string) (storage.ModelConnection, error) {
	return storage.ModelConnection{}, storage.ErrNotFound
}

func (s *policyStore) ListModelConnections(context.Context, string) ([]sqlcgen.ListModelConnectionsRow, error) {
	return []sqlcgen.ListModelConnectionsRow{{Vendor: "anthropic", Status: "active"}}, nil
}

func modelPolicyServer(t *testing.T, store *policyStore) *Server {
	t.Helper()
	catalog, err := modelcatalog.Parse(metronome.StandardCatalog)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := modelpolicy.New(modelpolicy.Config{Store: store, Catalog: catalog, ManagedVendors: []string{"openrouter"}})
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(Deps{ModelPolicy: policy})
}

var (
	billingAdmin = reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: "human", BillingAdmin: true}
	member       = reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: "member"}
	apiKey       = reqctx.Principal{OrgID: "org", Mode: "live", APIKeyID: "key", BillingAdmin: true}
)

func apiCode(t *testing.T, err error) apierror.Code {
	t.Helper()
	var apiErr *apierror.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want an API error", err)
	}
	return apiErr.Code()
}

func TestGetModelPolicyDefaultsForEveryMember(t *testing.T) {
	server := modelPolicyServer(t, &policyStore{})
	for _, p := range []reqctx.Principal{member, apiKey} {
		response, err := server.GetModelPolicy(reqctx.WithPrincipal(context.Background(), p), gen.GetModelPolicyRequestObject{})
		if err != nil {
			t.Fatal(err)
		}
		got := gen.ModelPolicy(response.(gen.GetModelPolicy200JSONResponse))
		if got.DefaultModel != nil || got.AllowedModels != nil || got.CustomerKeysOnly || got.UpdatedAt != nil {
			t.Fatalf("default policy = %+v", got)
		}
	}
}

func TestUpdateModelPolicyRequiresHumanBillingAdmin(t *testing.T) {
	store := &policyStore{}
	server := modelPolicyServer(t, store)
	body := &gen.UpdateModelPolicyJSONRequestBody{CustomerKeysOnly: true}
	for _, p := range []reqctx.Principal{member, apiKey} {
		_, err := server.UpdateModelPolicy(reqctx.WithPrincipal(context.Background(), p), gen.UpdateModelPolicyRequestObject{Body: body})
		if code := apiCode(t, err); code != apierror.CodeAuthorityLimitExceeded {
			t.Fatalf("principal %+v: code = %s", p, code)
		}
	}
	if store.policy != nil {
		t.Fatal("a non-admin changed the policy")
	}
}

func TestUpdateModelPolicyReportsTheBadField(t *testing.T) {
	server := modelPolicyServer(t, &policyStore{})
	ctx := reqctx.WithPrincipal(context.Background(), billingAdmin)
	empty := []string{}
	_, err := server.UpdateModelPolicy(ctx, gen.UpdateModelPolicyRequestObject{Body: &gen.UpdateModelPolicyJSONRequestBody{AllowedModels: &empty}})
	if code, param := renderedError(t, err); code != "invalid_parameter" || param != "allowed_models" {
		t.Fatalf("empty allowlist: code=%s param=%s", code, param)
	}
	unknown := "anthropic/claude-nope"
	_, err = server.UpdateModelPolicy(ctx, gen.UpdateModelPolicyRequestObject{Body: &gen.UpdateModelPolicyJSONRequestBody{DefaultModel: &unknown}})
	if code, param := renderedError(t, err); code != "invalid_parameter" || param != "default_model" {
		t.Fatalf("unknown default: code=%s param=%s", code, param)
	}
}

// renderedError writes err the way the API does and returns its wire code and
// param.
func renderedError(t *testing.T, err error) (string, string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	apierror.Write(recorder, httptest.NewRequest(http.MethodPut, "/v1/model_policy", nil), err)
	var body struct {
		Error struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Error.Code, body.Error.Param
}

func TestUpdateThenListModels(t *testing.T) {
	server := modelPolicyServer(t, &policyStore{})
	ctx := reqctx.WithPrincipal(context.Background(), billingAdmin)
	allowed := []string{"anthropic/claude-sonnet-5", "openrouter/openai/gpt-6-sol"}
	def := "anthropic/claude-sonnet-5"
	response, err := server.UpdateModelPolicy(ctx, gen.UpdateModelPolicyRequestObject{Body: &gen.UpdateModelPolicyJSONRequestBody{DefaultModel: &def, AllowedModels: &allowed, CustomerKeysOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	saved := gen.ModelPolicy(response.(gen.UpdateModelPolicy200JSONResponse))
	if saved.UpdatedAt == nil || saved.AllowedModels == nil || len(*saved.AllowedModels) != 2 {
		t.Fatalf("saved = %+v", saved)
	}
	listed, err := server.ListModels(reqctx.WithPrincipal(context.Background(), member), gen.ListModelsRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	list := listed.(gen.ListModels200JSONResponse)
	if list.HasMore || list.NextCursor != nil || len(list.Data) != 20 {
		t.Fatalf("list envelope: has_more=%v next=%v len=%d", list.HasMore, list.NextCursor, len(list.Data))
	}
	byID := map[string]gen.Model{}
	for _, m := range list.Data {
		byID[m.Id] = m
	}
	sonnet := byID["anthropic/claude-sonnet-5"]
	if !sonnet.Allowed || !sonnet.Default || sonnet.Credential != gen.ModelCredentialCustomer || sonnet.Legacy || sonnet.Pricing.Input != "2.00" {
		t.Fatalf("sonnet 5 = %+v", sonnet)
	}
	// Managed, but the workspace opted out of Shadway's keys.
	if sol := byID["openrouter/openai/gpt-6-sol"]; !sol.Managed || sol.Credential != gen.ModelCredentialUnavailable {
		t.Fatalf("gpt-6-sol = %+v", sol)
	}
	if old := byID["anthropic/claude-sonnet-4-5"]; old.Allowed || !old.Legacy {
		t.Fatalf("sonnet 4.5 = %+v", old)
	}
}

func TestModelEndpointsUnavailableWithoutAPolicyService(t *testing.T) {
	server := NewServer(Deps{})
	ctx := reqctx.WithPrincipal(context.Background(), billingAdmin)
	_, listErr := server.ListModels(ctx, gen.ListModelsRequestObject{})
	_, getErr := server.GetModelPolicy(ctx, gen.GetModelPolicyRequestObject{})
	_, putErr := server.UpdateModelPolicy(ctx, gen.UpdateModelPolicyRequestObject{Body: &gen.UpdateModelPolicyJSONRequestBody{}})
	for _, err := range []error{listErr, getErr, putErr} {
		if code := apiCode(t, err); code != apierror.CodeCapabilityUnavailable {
			t.Fatalf("code = %s", code)
		}
	}
}
