package provisioning_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// fakeProvisioner is a scriptable provider: it mints a distinct external ref
// per provision call, records every handle it is given, and fails on demand.
type fakeProvisioner struct {
	mu            sync.Mutex
	provisions    int
	repairs       int
	suspended     []string
	released      []string
	failProvision error
	pending       bool
	lastWebhook   provisioning.Webhook
	failRelease   error
	cost          *provisioning.Cost
}

func (f *fakeProvisioner) Provision(_ context.Context, req provisioning.ProvisionRequest) (provisioning.Resource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failProvision != nil {
		return provisioning.Resource{}, f.failProvision
	}
	if f.pending {
		// A partial provider resource: a domain awaiting DNS verification. It has an
		// external ref (so Repair can poll it) but no usable credentials yet.
		f.provisions++
		return provisioning.Resource{
			ExternalRef: "domain-" + req.ResourceID,
			Attributes:  []byte(`{"domain_status":"pending"}`),
		}, fmt.Errorf("awaiting verification: %w", provisioning.ErrPending)
	}
	f.provisions++
	f.lastWebhook = req.Webhook
	return provisioning.Resource{
		ExternalRef:       fmt.Sprintf("ext-%s-%d", req.ResourceID, f.provisions),
		Credentials:       []byte("secret-credential-material"),
		Attributes:        []byte(`{"region":"us-east"}`),
		WebhookConfigured: req.Webhook.URL != "",
		Cost:              f.cost,
	}, nil
}

func (f *fakeProvisioner) Suspend(_ context.Context, h provisioning.Handle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspended = append(f.suspended, h.ExternalRef)
	return nil
}

func (f *fakeProvisioner) Repair(_ context.Context, h provisioning.Handle) (provisioning.Resource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repairs++
	if f.pending {
		return provisioning.Resource{Attributes: []byte(`{"domain_status":"pending"}`)},
			fmt.Errorf("still pending: %w", provisioning.ErrPending)
	}
	return provisioning.Resource{}, nil
}

func (f *fakeProvisioner) Release(_ context.Context, h provisioning.Handle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRelease != nil {
		return f.failRelease
	}
	f.released = append(f.released, h.ExternalRef)
	return nil
}

func (f *fakeProvisioner) snapshot() fakeProvisioner {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeProvisioner{
		provisions: f.provisions, repairs: f.repairs,
		suspended:   append([]string(nil), f.suspended...),
		released:    append([]string(nil), f.released...),
		lastWebhook: f.lastWebhook,
	}
}

func (f *fakeProvisioner) setFailures(provision, release error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failProvision, f.failRelease = provision, release
}

// fixture wires the service over a real store with the fake provisioner
// registered for email_inbox under the internal name "fakemail".
type fixture struct {
	store  *storage.Store
	svc    *provisioning.Service
	cipher *secrets.Cipher
	fake   *fakeProvisioner
	orgID  string
}

func newFixture(t *testing.T, webhookBase string) *fixture {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Provisioning Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}

	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeProvisioner{}
	registry := provisioning.NewRegistry()
	registry.Register("email_inbox", "fakemail", fake)

	svc := provisioning.NewService(provisioning.Deps{
		Store: store, Cipher: cipher, Registry: registry, Clock: realClock{},
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		WebhookBaseURL: webhookBase,
	})
	return &fixture{store: store, svc: svc, cipher: cipher, fake: fake, orgID: orgID}
}

func (f *fixture) provision(t *testing.T, key string) storage.ManagedResource {
	t.Helper()
	row, err := f.svc.Provision(context.Background(), f.orgID, "test", provisioning.ProvisionSpec{
		ResourceType: "email_inbox", IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	return row
}

// TestProvisionActivatesAndSealsSecrets is the core promise: a provision lands
// active, provider identity and credentials are stored ONLY as ciphertext bound
// to this exact row, the webhook was configured with a minted secret, and the
// provider's charge is on the cost ledger.
func TestProvisionActivatesAndSealsSecrets(t *testing.T) {
	f := newFixture(t, "https://api.example.com")
	f.fake.cost = &provisioning.Cost{Kind: "provision", AmountMicros: 500_000, Currency: "USD"}
	ctx := context.Background()

	row := f.provision(t, "inbox-1")
	if row.Status != storage.ResourceActive {
		t.Fatalf("status = %q, want active (last_error %q)", row.Status, row.LastError)
	}
	if !row.WebhookConfigured {
		t.Fatal("webhook was not configured")
	}
	wantRef := "ext-" + row.ID + "-1"
	if bytes.Contains(row.ExternalRefCiphertext, []byte(wantRef)) ||
		bytes.Contains(row.CredentialsCiphertext, []byte("secret-credential-material")) {
		t.Fatal("provider secrets stored in the clear")
	}

	ref, err := f.cipher.OpenFor(
		secrets.ManagedResourcePurpose(f.orgID, "test", row.ID, "external-ref"), row.ExternalRefCiphertext)
	if err != nil {
		t.Fatalf("open external ref: %v", err)
	}
	if string(ref) != wantRef {
		t.Fatalf("external ref = %q, want %q", ref, wantRef)
	}
	// The same blob under another row's purpose must not open: the binding is
	// what stops a copied ciphertext from crossing rows or tenants.
	if _, err := f.cipher.OpenFor(
		secrets.ManagedResourcePurpose(f.orgID, "test", "mr_other", "external-ref"), row.ExternalRefCiphertext); err == nil {
		t.Fatal("ciphertext opened under a foreign row's purpose")
	}

	secret, err := f.cipher.OpenFor(
		secrets.ManagedResourcePurpose(f.orgID, "test", row.ID, "webhook-secret"), row.WebhookSecretCiphertext)
	if err != nil {
		t.Fatalf("open webhook secret: %v", err)
	}
	snap := f.fake.snapshot()
	if snap.lastWebhook.URL != "https://api.example.com/ingress/fakemail" {
		t.Fatalf("webhook url = %q", snap.lastWebhook.URL)
	}
	if snap.lastWebhook.Secret != string(secret) || !strings.HasPrefix(string(secret), "whsec_") {
		t.Fatal("stored webhook secret does not match the one the provider received")
	}

	costs, err := f.store.ListProviderCostsByResource(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(costs) != 1 || costs[0].AmountMicros != 500_000 || costs[0].Provider != "fakemail" {
		t.Fatalf("costs = %+v, want one 500000-micro fakemail charge", costs)
	}
}

// TestProvisionIsIdempotent proves a replayed request returns the original
// resource without a second provider call.
func TestProvisionIsIdempotent(t *testing.T) {
	f := newFixture(t, "")
	first := f.provision(t, "inbox-idem")
	replay := f.provision(t, "inbox-idem")
	if replay.ID != first.ID {
		t.Fatalf("replay produced %s, want %s", replay.ID, first.ID)
	}
	if n := f.fake.snapshot().provisions; n != 1 {
		t.Fatalf("provider was called %d times, want 1", n)
	}
}

// TestProvisionWithoutProvisionerFailsClosed: an unbacked resource type is
// rejected before any row exists — nothing is parked that nothing can drive.
func TestProvisionWithoutProvisionerFailsClosed(t *testing.T) {
	f := newFixture(t, "")
	_, err := f.svc.Provision(context.Background(), f.orgID, "test", provisioning.ProvisionSpec{
		ResourceType: "browser_pool", IdempotencyKey: "nope-1",
	})
	if !errors.Is(err, provisioning.ErrNoProvisioner) {
		t.Fatalf("err = %v, want ErrNoProvisioner", err)
	}
}

// TestProvisionFailureSettlesFailedAndRepairRetries: a provider rejection lands
// the row in failed with the cause recorded, and an operator repair re-runs the
// provision to active.
func TestProvisionFailureSettlesFailedAndRepairRetries(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	f.fake.setFailures(errors.New("quota exhausted"), nil)

	_, err := f.svc.Provision(ctx, f.orgID, "test", provisioning.ProvisionSpec{
		ResourceType: "email_inbox", IdempotencyKey: "inbox-fail",
	})
	if err == nil {
		t.Fatal("provision succeeded, want provider failure")
	}
	rows, err := f.store.ListManagedResources(ctx, f.orgID, "test", storage.ManagedResourceFilter{}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != storage.ResourceFailed ||
		!strings.Contains(rows[0].LastError, "quota exhausted") {
		t.Fatalf("rows = %+v, want one failed row recording the cause", rows)
	}

	f.fake.setFailures(nil, nil)
	repaired, err := f.svc.Repair(ctx, rows[0].ID, f.orgID, "test")
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if repaired.Status != storage.ResourceActive || repaired.LastError != "" {
		t.Fatalf("repaired = %q (err %q), want active", repaired.Status, repaired.LastError)
	}
}

// TestSuspendAndRepairRoundTrip: suspend keeps the provider identity so repair
// can bring the resource back; a second suspend is a no-op; suspending a
// released resource is an invalid transition.
func TestSuspendAndRepairRoundTrip(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	row := f.provision(t, "inbox-susp")

	suspended, err := f.svc.Suspend(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if suspended.Status != storage.ResourceSuspended || len(suspended.CredentialsCiphertext) == 0 {
		t.Fatalf("suspended = %q creds %d bytes, want suspended with credentials kept",
			suspended.Status, len(suspended.CredentialsCiphertext))
	}
	snap := f.fake.snapshot()
	if len(snap.suspended) != 1 || snap.suspended[0] != "ext-"+row.ID+"-1" {
		t.Fatalf("provider suspend calls = %v, want the decrypted external ref", snap.suspended)
	}

	if again, err := f.svc.Suspend(ctx, row.ID, f.orgID, "test"); err != nil ||
		again.Status != storage.ResourceSuspended {
		t.Fatalf("re-suspend = %v %v, want silent no-op", again.Status, err)
	}
	if n := len(f.fake.snapshot().suspended); n != 1 {
		t.Fatalf("re-suspend called the provider (%d calls)", n)
	}

	repaired, err := f.svc.Repair(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Status != storage.ResourceActive || f.fake.snapshot().repairs != 1 {
		t.Fatalf("repair = %q (%d provider repairs), want active via in-place repair",
			repaired.Status, f.fake.snapshot().repairs)
	}

	if _, err := f.svc.Release(ctx, row.ID, f.orgID, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Suspend(ctx, row.ID, f.orgID, "test"); !errors.Is(err, storage.ErrInvalidResourceState) {
		t.Fatalf("suspend released = %v, want ErrInvalidResourceState", err)
	}
}

// TestReleaseDropsSecretsAndIsIdempotent: release returns the provider resource
// and removes every stored secret; releasing again is a no-op.
func TestReleaseDropsSecretsAndIsIdempotent(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	row := f.provision(t, "inbox-rel")

	released, err := f.svc.Release(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if released.Status != storage.ResourceReleased {
		t.Fatalf("status = %q, want released", released.Status)
	}
	if released.ExternalRefCiphertext != nil || released.CredentialsCiphertext != nil ||
		released.WebhookSecretCiphertext != nil {
		t.Fatal("release kept provider secrets")
	}
	snap := f.fake.snapshot()
	if len(snap.released) != 1 || snap.released[0] != "ext-"+row.ID+"-1" {
		t.Fatalf("provider release calls = %v", snap.released)
	}

	if again, err := f.svc.Release(ctx, row.ID, f.orgID, "test"); err != nil ||
		again.Status != storage.ResourceReleased {
		t.Fatalf("re-release = %v %v, want silent no-op", again, err)
	}
	if n := len(f.fake.snapshot().released); n != 1 {
		t.Fatalf("re-release called the provider (%d calls)", n)
	}
}

// TestReassignReplacesProviderResource: the row survives, the provider identity
// changes — old released, new provisioned.
func TestReassignReplacesProviderResource(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	row := f.provision(t, "inbox-reassign")

	reassigned, err := f.svc.Reassign(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if reassigned.ID != row.ID || reassigned.Status != storage.ResourceActive {
		t.Fatalf("reassigned = %s %q, want same row active", reassigned.ID, reassigned.Status)
	}
	snap := f.fake.snapshot()
	if len(snap.released) != 1 || snap.released[0] != "ext-"+row.ID+"-1" || snap.provisions != 2 {
		t.Fatalf("provider calls = released %v, provisions %d; want old ref released and a second provision",
			snap.released, snap.provisions)
	}
	ref, err := f.cipher.OpenFor(
		secrets.ManagedResourcePurpose(f.orgID, "test", row.ID, "external-ref"), reassigned.ExternalRefCiphertext)
	if err != nil {
		t.Fatal(err)
	}
	if string(ref) != "ext-"+row.ID+"-2" {
		t.Fatalf("external ref = %q, want the replacement resource", ref)
	}
}

// TestReconcilerRecoversStrandedProvision: a row opened but never driven — the
// crash-between-insert-and-provider-call shape — is picked up and driven to
// active without any operator action.
func TestReconcilerRecoversStrandedProvision(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	stranded, err := f.store.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: f.orgID, Mode: "test", ResourceType: "email_inbox",
		Provider: "fakemail", IdempotencyKey: "inbox-stranded",
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := provisioning.NewReconciler(f.svc, provisioning.ReconcilerConfig{
		Interval: 10 * time.Millisecond, Stale: time.Nanosecond,
	})
	rec.Start()
	t.Cleanup(rec.Stop)

	waitForStatus(t, f, stranded.ID, storage.ResourceActive)
}

// TestReconcilerRetriesFailedRelease: a release the provider rejects stays in
// releasing and the reconciler retries it until the provider lets go — the row
// cannot silently keep costing money.
func TestReconcilerRetriesFailedRelease(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	row := f.provision(t, "inbox-relretry")

	f.fake.setFailures(nil, errors.New("provider outage"))
	if _, err := f.svc.Release(ctx, row.ID, f.orgID, "test"); err == nil {
		t.Fatal("release succeeded, want provider failure")
	}
	mid, err := f.store.GetManagedResource(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if mid.Status != storage.ResourceReleasing || !strings.Contains(mid.LastError, "provider outage") {
		t.Fatalf("row = %q (%q), want releasing with the cause recorded", mid.Status, mid.LastError)
	}

	f.fake.setFailures(nil, nil)
	rec := provisioning.NewReconciler(f.svc, provisioning.ReconcilerConfig{
		Interval: 10 * time.Millisecond, Stale: time.Nanosecond,
	})
	rec.Start()
	t.Cleanup(rec.Stop)

	waitForStatus(t, f, row.ID, storage.ResourceReleased)
}

// waitForStatus polls until the resource reaches the wanted status or the
// deadline passes.
func waitForStatus(t *testing.T, f *fixture, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		row, err := f.store.GetManagedResource(context.Background(), id, f.orgID, "test")
		if err != nil {
			t.Fatal(err)
		}
		if row.Status == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	row, _ := f.store.GetManagedResource(context.Background(), id, f.orgID, "test")
	t.Fatalf("resource %s never reached %q (currently %q, err %q)", id, want, row.Status, row.LastError)
}

// TestProvisionPendingParksResource proves ErrPending is an outcome, not a
// failure: a provider that reports a partial resource parks the row in
// provisioning with the reason, seals what it returned, and the reconciler drives
// it to active once the provider settles.
func TestProvisionPendingParksResource(t *testing.T) {
	f := newFixture(t, "")
	f.fake.pending = true
	ctx := context.Background()

	row := f.provision(t, "domain-pending")
	if row.Status != storage.ResourceProvisioning {
		t.Fatalf("status = %q, want provisioning (last_error %q)", row.Status, row.LastError)
	}
	if row.LastError == "" {
		t.Fatal("a pending resource should carry its reason in last_error")
	}
	if len(row.ExternalRefCiphertext) == 0 {
		t.Fatal("the pending partial resource's external ref should be sealed")
	}

	// A repair while the provider is still pending keeps the row parked.
	repaired, err := f.svc.Repair(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if repaired.Status != storage.ResourceProvisioning {
		t.Fatalf("still-pending repair = %q, want provisioning", repaired.Status)
	}

	// Verification completes; the next repair lands active.
	f.fake.pending = false
	active, err := f.svc.Repair(ctx, row.ID, f.orgID, "test")
	if err != nil {
		t.Fatalf("repair to active: %v", err)
	}
	if active.Status != storage.ResourceActive {
		t.Fatalf("verified repair = %q, want active", active.Status)
	}
}
