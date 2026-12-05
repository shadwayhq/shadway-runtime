package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeMailboxClock struct{ now time.Time }

func (c *fakeMailboxClock) Now() time.Time { return c.now }

// fakeMailboxBackend stands in for both the store and the provisioning
// service, so the handler sees one consistent set of rows.
type fakeMailboxBackend struct {
	entitled bool
	rows     map[string]storage.ManagedResource
	creds    map[string][]byte
	sources  map[string]string
	spec     provisioning.ProvisionSpec
	repairs  int
	// connectOnRepair makes the next Repair settle the row active.
	connectOnRepair bool
	synced          bool
}

func newFakeMailboxBackend() *fakeMailboxBackend {
	return &fakeMailboxBackend{rows: map[string]storage.ManagedResource{}, creds: map[string][]byte{}, sources: map[string]string{}}
}

func (b *fakeMailboxBackend) GetManagedResource(_ context.Context, id, orgID, mode string) (storage.ManagedResource, error) {
	row, ok := b.rows[id]
	if !ok || row.OrgID != orgID || row.Mode != mode {
		return storage.ManagedResource{}, storage.ErrNotFound
	}
	return row, nil
}

func (b *fakeMailboxBackend) ListManagedResources(_ context.Context, orgID, mode string, f storage.ManagedResourceFilter, _ int32, _ *time.Time, _ *string) ([]storage.ManagedResource, error) {
	var out []storage.ManagedResource
	for _, row := range b.rows {
		if row.OrgID == orgID && row.Mode == mode && row.ResourceType == f.ResourceTypes[0] {
			out = append(out, row)
		}
	}
	return out, nil
}

func (b *fakeMailboxBackend) FindSourceInstanceByConnection(_ context.Context, _, _ string, kind source.Kind, connectionID string) (storage.SourceInstance, error) {
	id, ok := b.sources[connectionID]
	if !ok || kind != source.KindGmail {
		return storage.SourceInstance{}, storage.ErrNotFound
	}
	return storage.SourceInstance{Instance: source.Instance{ID: id}}, nil
}

func (b *fakeMailboxBackend) GetEntitlement(_ context.Context, _, _, addon string) (storage.Entitlement, error) {
	if !b.entitled || addon != "mailbox" {
		return storage.Entitlement{}, storage.ErrNotFound
	}
	return storage.Entitlement{Addon: addon, Status: storage.EntitlementActive}, nil
}

func (b *fakeMailboxBackend) Provision(_ context.Context, orgID, mode string, spec provisioning.ProvisionSpec) (storage.ManagedResource, error) {
	b.spec = spec
	var attrs struct {
		Toolkit string `json:"toolkit"`
	}
	_ = json.Unmarshal(spec.Attributes, &attrs)
	row := storage.ManagedResource{
		ID: "mr_01K2GZFA2B3C4D5E6F7GHJKMNP", OrgID: orgID, Mode: mode, ResourceType: "email_inbox",
		Status:     storage.ResourceProvisioning,
		Attributes: []byte(`{"toolkit":"` + attrs.Toolkit + `","connection_status":"pending"}`),
	}
	b.rows[row.ID] = row
	b.creds[row.ID] = []byte(`{"connect_url":"https://connect.example/link"}`)
	return row, nil
}

func (b *fakeMailboxBackend) Repair(_ context.Context, id, _, _ string) (storage.ManagedResource, error) {
	b.repairs++
	row := b.rows[id]
	if b.connectOnRepair {
		row.Status = storage.ResourceActive
		row.Attributes = []byte(`{"toolkit":"gmail","connection_status":"active","address":"dispatch@example.com"}`)
		b.creds[id] = []byte(`{"ref":"packed"}`)
		b.sources[id] = "src_01K2GZFA2B3C4D5E6F7GHJKMNP"
		b.rows[id] = row
	}
	return row, nil
}

func (b *fakeMailboxBackend) Release(_ context.Context, id, _, _ string) (storage.ManagedResource, error) {
	row := b.rows[id]
	row.Status = storage.ResourceReleased
	b.rows[id] = row
	return row, nil
}

func (b *fakeMailboxBackend) OpenCredentials(_ context.Context, id, _, _ string) ([]byte, error) {
	return b.creds[id], nil
}

func mailboxServer(b *fakeMailboxBackend, clock *fakeMailboxClock) *Server {
	svc := service.NewMailboxResources(service.MailboxResourcesDeps{
		Store: b, Provisioner: b, Clock: clock,
		SyncCatalog: func(context.Context, string, string) error { b.synced = true; return nil },
		Config: service.MailboxResourcesConfig{
			Providers:     []string{"gmail"},
			ReturnOrigins: []string{"https://app.example.com"},
		},
	})
	return NewServer(Deps{MailboxResources: svc})
}

func mailboxContext() context.Context {
	return reqctx.WithPrincipal(context.Background(), reqctx.Principal{OrgID: "org_1", Mode: "live", HumanUserID: "user_1"})
}

func createMailboxRequest(provider gen.MailboxProvider, returnURL *string) gen.CreateMailboxResourceRequestObject {
	return gen.CreateMailboxResourceRequestObject{
		Params: gen.CreateMailboxResourceParams{IdempotencyKey: "idem-key-1"},
		Body:   &gen.CreateMailboxResourceJSONRequestBody{Provider: provider, ReturnUrl: returnURL},
	}
}

func TestCreateMailboxResourceReturnsPendingConnectLink(t *testing.T) {
	b := newFakeMailboxBackend()
	b.entitled = true
	server := mailboxServer(b, &fakeMailboxClock{now: time.Now()})
	returnURL := "https://app.example.com/onboarding/mailbox"
	resp, err := server.CreateMailboxResource(mailboxContext(), createMailboxRequest(gen.MailboxProviderGmail, &returnURL))
	if err != nil {
		t.Fatal(err)
	}
	body := resp.(gen.CreateMailboxResource201JSONResponse).Body
	if body.Status != gen.MailboxResourceStatusPending || body.ConnectUrl == nil || *body.ConnectUrl != "https://connect.example/link" || body.Address != nil || !body.Livemode {
		t.Fatalf("body=%+v", body)
	}
	// The organization owns the vendor-side connection, so every mailbox of a
	// workspace shares one stable vendor user.
	var attrs map[string]string
	if err := json.Unmarshal(b.spec.Attributes, &attrs); err != nil {
		t.Fatal(err)
	}
	if attrs["toolkit"] != "gmail" || attrs["user"] != "org_1" || attrs["callback_url"] != returnURL || b.spec.IdempotencyKey != "api:mailbox:idem-key-1" {
		t.Fatalf("spec=%+v attrs=%v", b.spec, attrs)
	}
	if !b.synced {
		t.Fatal("mailbox capabilities were not installed")
	}
}

func TestCreateMailboxResourceRequiresAddon(t *testing.T) {
	b := newFakeMailboxBackend()
	server := mailboxServer(b, &fakeMailboxClock{now: time.Now()})
	_, err := server.CreateMailboxResource(mailboxContext(), createMailboxRequest(gen.MailboxProviderGmail, nil))
	var apiErr *apierror.Error
	if !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeCapabilityNotEnabled {
		t.Fatalf("err=%v", err)
	}
	if len(b.rows) != 0 {
		t.Fatal("provisioned without the add-on")
	}
}

func TestCreateMailboxResourceValidation(t *testing.T) {
	evil := "https://app.example.com.evil.test/cb"
	relative := "/onboarding"
	cases := []struct {
		name     string
		req      gen.CreateMailboxResourceRequestObject
		wantCode apierror.Code
	}{
		{name: "missing body", req: gen.CreateMailboxResourceRequestObject{Params: gen.CreateMailboxResourceParams{IdempotencyKey: "idem-key-1"}}, wantCode: apierror.CodeMissingParameter},
		{name: "unknown provider", req: createMailboxRequest("yahoo", nil), wantCode: apierror.CodeInvalidParameter},
		{name: "unconfigured provider", req: createMailboxRequest(gen.MailboxProviderOutlook, nil), wantCode: apierror.CodeCapabilityUnavailable},
		{name: "lookalike origin", req: createMailboxRequest(gen.MailboxProviderGmail, &evil), wantCode: apierror.CodeInvalidParameter},
		{name: "relative return url", req: createMailboxRequest(gen.MailboxProviderGmail, &relative), wantCode: apierror.CodeInvalidParameter},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeMailboxBackend()
			b.entitled = true
			server := mailboxServer(b, &fakeMailboxClock{now: time.Now()})
			_, err := server.CreateMailboxResource(mailboxContext(), tc.req)
			var apiErr *apierror.Error
			if !errors.As(err, &apiErr) || apiErr.Code() != tc.wantCode {
				t.Fatalf("err=%v, want %s", err, tc.wantCode)
			}
			if len(b.rows) != 0 {
				t.Fatal("provisioned an invalid request")
			}
		})
	}
}

func TestGetMailboxResourceConvergesAndThrottlesChecks(t *testing.T) {
	b := newFakeMailboxBackend()
	b.entitled = true
	clock := &fakeMailboxClock{now: time.Now()}
	server := mailboxServer(b, clock)
	ctx := mailboxContext()
	created, err := server.CreateMailboxResource(ctx, createMailboxRequest(gen.MailboxProviderGmail, nil))
	if err != nil {
		t.Fatal(err)
	}
	id := created.(gen.CreateMailboxResource201JSONResponse).Body.Id
	get := func() gen.MailboxResource {
		t.Helper()
		resp, err := server.GetMailboxResource(ctx, gen.GetMailboxResourceRequestObject{MailboxResourceId: id})
		if err != nil {
			t.Fatal(err)
		}
		return resp.(gen.GetMailboxResource200JSONResponse).Body
	}
	if got := get(); got.Status != gen.MailboxResourceStatusPending || b.repairs != 1 {
		t.Fatalf("first poll=%+v repairs=%d", got, b.repairs)
	}
	// Consent lands, but a poll inside the interval does not call the vendor.
	b.connectOnRepair = true
	if got := get(); got.Status != gen.MailboxResourceStatusPending || b.repairs != 1 {
		t.Fatalf("throttled poll=%+v repairs=%d", got, b.repairs)
	}
	clock.now = clock.now.Add(6 * time.Second)
	got := get()
	if got.Status != gen.MailboxResourceStatusActive || got.Address == nil || *got.Address != "dispatch@example.com" ||
		got.Source == nil || *got.Source != "src_01K2GZFA2B3C4D5E6F7GHJKMNP" || got.ConnectUrl != nil {
		t.Fatalf("active=%+v", got)
	}
	// An active mailbox is never re-checked inline.
	clock.now = clock.now.Add(time.Minute)
	get()
	if b.repairs != 2 {
		t.Fatalf("repairs=%d", b.repairs)
	}
}

func TestReleaseMailboxResourceAndTypeIsolation(t *testing.T) {
	b := newFakeMailboxBackend()
	b.entitled = true
	server := mailboxServer(b, &fakeMailboxClock{now: time.Now()})
	ctx := mailboxContext()
	b.rows["mr_PHONE"] = storage.ManagedResource{ID: "mr_PHONE", OrgID: "org_1", Mode: "live", ResourceType: "sms_sender", Status: storage.ResourceActive}
	_, err := server.ReleaseMailboxResource(ctx, gen.ReleaseMailboxResourceRequestObject{MailboxResourceId: "mr_PHONE"})
	var apiErr *apierror.Error
	if !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeResourceMissing {
		t.Fatalf("released another resource type: %v", err)
	}
	created, err := server.CreateMailboxResource(ctx, createMailboxRequest(gen.MailboxProviderGmail, nil))
	if err != nil {
		t.Fatal(err)
	}
	id := created.(gen.CreateMailboxResource201JSONResponse).Body.Id
	resp, err := server.ReleaseMailboxResource(ctx, gen.ReleaseMailboxResourceRequestObject{MailboxResourceId: id})
	if err != nil {
		t.Fatal(err)
	}
	if body := resp.(gen.ReleaseMailboxResource200JSONResponse).Body; body.Status != gen.MailboxResourceStatusReleased || body.ConnectUrl != nil {
		t.Fatalf("released=%+v", body)
	}
	list, err := server.ListMailboxResources(ctx, gen.ListMailboxResourcesRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	if data := list.(gen.ListMailboxResources200JSONResponse).Body.Data; len(data) != 1 || data[0].Id != id {
		t.Fatalf("list=%+v", data)
	}
}

func TestMailboxResourcesWithoutProvider(t *testing.T) {
	server := NewServer(Deps{})
	_, err := server.CreateMailboxResource(mailboxContext(), createMailboxRequest(gen.MailboxProviderGmail, nil))
	var apiErr *apierror.Error
	if !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeCapabilityUnavailable {
		t.Fatalf("err=%v", err)
	}
}
