package phonebind

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind/telnyxsupply"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// testClock is a mutable clock so a test can fast-forward past a quarantine
// cooldown without sleeping.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeRetellNumbers is a minimal in-memory stand-in for Retell's number
// endpoints — the phonebind tests cannot import the phone module's internal
// fake, so this covers exactly the import/update/get/delete calls the connect
// helpers make and tracks the bound outbound agent for binding verification.
func fakeRetellNumbers() *httptest.Server {
	type number struct {
		Phone    string `json:"phone_number"`
		Outbound []struct {
			AgentID string `json:"agent_id"`
			Weight  int    `json:"weight"`
		} `json:"outbound_agents"`
		Inbound []any `json:"inbound_agents"`
	}
	var mu sync.Mutex
	numbers := map[string]*number{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /import-phone-number", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PhoneNumber string `json:"phone_number"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		numbers[body.PhoneNumber] = &number{Phone: body.PhoneNumber}
		mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]any{"phone_number": body.PhoneNumber})
	})
	mux.HandleFunc("PATCH /update-phone-number/{e164}", func(w http.ResponseWriter, r *http.Request) {
		e164 := r.PathValue("e164")
		var body number
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		n, ok := numbers[e164]
		if ok {
			n.Outbound = body.Outbound
		}
		mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, n)
	})
	mux.HandleFunc("GET /get-phone-number/{e164}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n, ok := numbers[r.PathValue("e164")]
		mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, n)
	})
	mux.HandleFunc("DELETE /delete-phone-number/{e164}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		delete(numbers, r.PathValue("e164"))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	return httptest.NewServer(mux)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fakeSupply is an in-memory numberSupply that tracks purchase count so a test
// can prove the pool is drawn from before buying.
type fakeSupply struct {
	mu        sync.Mutex
	purchases int
	owned     map[string]string // e164 -> id
	// slowOrders makes Purchase accept the order without the number showing
	// on the account yet, the way Telnyx settles an order asynchronously.
	slowOrders bool
	ordered    map[string]bool // e164 -> order accepted, not yet active
	// orderStatus is what OrderStatus reports for every order; empty is pending.
	// orderErr fails every status read, and noOrderID leaves Purchase's order id
	// empty, as when Telnyx's order response did not decode.
	orderStatus string
	orderErr    error
	noOrderID   bool
}

func newFakeSupply() *fakeSupply { return &fakeSupply{owned: map[string]string{}} }

func (f *fakeSupply) Search(_ context.Context, _, _ string) ([]telnyxsupply.AvailableNumber, error) {
	n, _ := rand.Int(rand.Reader, big.NewInt(10_000_000))
	return []telnyxsupply.AvailableNumber{{PhoneNumber: fmt.Sprintf("+1415%07d", n.Int64())}}, nil
}

func (f *fakeSupply) Purchase(_ context.Context, e164 string) (telnyxsupply.PurchasedNumber, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.purchases++
	if f.slowOrders {
		if f.ordered == nil {
			f.ordered = map[string]bool{}
		}
		f.ordered[e164] = true
		order := "order_" + e164
		if f.noOrderID {
			order = ""
		}
		return telnyxsupply.PurchasedNumber{PhoneNumber: e164, OrderID: order}, telnyxsupply.ErrOrderPending
	}
	id := ids.New("pnid")
	f.owned[e164] = id
	return telnyxsupply.PurchasedNumber{ID: id, PhoneNumber: e164}, nil
}

func (f *fakeSupply) FindOwnedByE164(_ context.Context, e164 string) (telnyxsupply.PurchasedNumber, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.owned[e164]; ok {
		return telnyxsupply.PurchasedNumber{ID: id, PhoneNumber: e164}, nil
	}
	return telnyxsupply.PurchasedNumber{}, nil
}

func (f *fakeSupply) Release(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for e164, owned := range f.owned {
		if owned == id {
			delete(f.owned, e164)
		}
	}
	return nil
}

func (f *fakeSupply) Offers(_ context.Context, _ telnyxsupply.OfferQuery) ([]telnyxsupply.Offer, error) {
	n, _ := rand.Int(rand.Reader, big.NewInt(10_000_000))
	return []telnyxsupply.Offer{{PhoneNumber: fmt.Sprintf("+1415%07d", n.Int64()), Locality: "San Francisco", Region: "CA", Type: "local"}}, nil
}

func (f *fakeSupply) SetCallerName(_ context.Context, _, _ string) error { return nil }

func (f *fakeSupply) OrderStatus(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.orderErr != nil {
		return "", f.orderErr
	}
	if f.orderStatus == "" {
		return telnyxsupply.OrderPending, nil
	}
	return f.orderStatus, nil
}

// activateOrders lands every accepted order on the account.
func (f *fakeSupply) activateOrders() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for e164 := range f.ordered {
		f.owned[e164] = ids.New("pnid")
		delete(f.ordered, e164)
	}
}

func (f *fakeSupply) purchaseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.purchases
}

type convergerFixture struct {
	store     *storage.Store
	converger *Converger
	pool      *Pool
	supply    *fakeSupply
	clock     *testClock
	orgID     string
}

func newConvergerFixture(t *testing.T) *convergerFixture {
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
	if err := store.CreateOrganization(ctx, orgID, "Phone Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x22}, 32))
	if err != nil {
		t.Fatal(err)
	}
	retell := fakeRetellNumbers()
	t.Cleanup(retell.Close)
	clock := &testClock{t: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)}

	p, err := phone.New(phone.Config{
		APIKey: "key_test", BaseURL: retell.URL,
		VoiceAgentID: "agent_default", VoiceAgentVersion: 2,
		Store: &callStore{store: store}, Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	supply := newFakeSupply()
	cfg := Config{VoiceAgentID: "agent_default", VoiceAgentVersion: 2, QuarantineWindow: time.Hour, SIPTerminationURI: "sip.telnyx.com"}
	prov := &Provisioner{provider: p, supply: supply, store: store, clock: clock, cfg: cfg}

	registry := provisioning.NewRegistry()
	registry.Register(ResourceType, ProviderName, prov)
	svc := provisioning.NewService(provisioning.Deps{
		Store: store, Cipher: cipher, Registry: registry, Clock: clock,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	pool := &Pool{
		provider: p, store: store, provisioning: svc, clock: clock,
		voiceAgentID: "agent_default", voiceAgentVersion: 2, quarantine: time.Hour,
	}
	return &convergerFixture{
		store: store, converger: &Converger{pool: pool, store: store, clock: clock},
		pool: pool, supply: supply, clock: clock, orgID: orgID,
	}
}

func (f *convergerFixture) seedAgent(t *testing.T) string {
	t.Helper()
	a, err := f.store.CreateAgent(context.Background(), storage.NewAgent{
		OrgID: f.orgID, Mode: "test", Name: "A", Model: "anthropic/claude-x", Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	return a.ID
}

// TestConvergeProvisionsAndBinds proves the low-latency path: an agent that wants
// phone with an empty pool provisions a number, imports it, binds the voice
// agent, and reports ready with an E.164.
func TestConvergeProvisionsAndBinds(t *testing.T) {
	f := newConvergerFixture(t)
	ctx := context.Background()
	agentID := f.seedAgent(t)

	if err := f.converger.ConvergeAgent(ctx, f.orgID, "test", agentID, &PhoneDesired{AreaCode: "415"}, 0); err != nil {
		t.Fatalf("converge: %v", err)
	}
	status, err := f.converger.CapabilityStatus(ctx, f.orgID, "test", agentID, true)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != StatusReady || status.Number == "" {
		t.Fatalf("status = %+v, want ready with a number", status)
	}
	if f.supply.purchaseCount() != 1 {
		t.Fatalf("purchases = %d, want 1", f.supply.purchaseCount())
	}
}

// TestConvergePoolFirst proves a second agent reuses a released number from the
// pool instead of buying a new one.
func TestConvergePoolFirst(t *testing.T) {
	f := newConvergerFixture(t)
	ctx := context.Background()
	agentA := f.seedAgent(t)
	agentB := f.seedAgent(t)

	if err := f.converger.ConvergeAgent(ctx, f.orgID, "test", agentA, &PhoneDesired{}, 0); err != nil {
		t.Fatal(err)
	}
	// Agent A drops phone: drain, then sweep detaches+quarantines; advancing past
	// the cooldown and sweeping again returns the number to the pool.
	if err := f.converger.ConvergeAgent(ctx, f.orgID, "test", agentA, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.converger.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.GetPhoneNumberByAgent(ctx, agentA, f.orgID, "test"); err == nil {
		t.Fatal("agent A should hold no assigned number after drain")
	}
	f.clock.advance(2 * time.Hour)
	if err := f.converger.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	beforeBuys := f.supply.purchaseCount()
	if err := f.converger.ConvergeAgent(ctx, f.orgID, "test", agentB, &PhoneDesired{}, 0); err != nil {
		t.Fatal(err)
	}
	if f.supply.purchaseCount() != beforeBuys {
		t.Fatalf("agent B bought a new number (%d -> %d); it should reuse the pool", beforeBuys, f.supply.purchaseCount())
	}
	status, _ := f.converger.CapabilityStatus(ctx, f.orgID, "test", agentB, true)
	if status.Status != StatusReady {
		t.Fatalf("agent B status = %+v, want ready", status)
	}
}

// TestConvergeQuota proves the quota refuses provisioning past the ceiling.
func TestConvergeQuota(t *testing.T) {
	f := newConvergerFixture(t)
	ctx := context.Background()
	agentA := f.seedAgent(t)
	agentB := f.seedAgent(t)

	if err := f.converger.ConvergeAgent(ctx, f.orgID, "test", agentA, &PhoneDesired{}, 1); err != nil {
		t.Fatal(err)
	}
	// Asking for an area code wants a number of its own, which the quota
	// refuses.
	err := f.converger.ConvergeAgent(ctx, f.orgID, "test", agentB, &PhoneDesired{AreaCode: "415"}, 1)
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("second converge = %v, want ErrQuotaExceeded", err)
	}
}

// TestConvergeSharesTheDefaultNumber proves a job's agent that asks for no
// particular number calls from the workspace's default instead of buying one:
// every chat job runs as its own agent, so buying per agent bought per job.
func TestConvergeSharesTheDefaultNumber(t *testing.T) {
	f := newConvergerFixture(t)
	ctx := context.Background()
	first := f.seedAgent(t)
	if err := f.converger.ConvergeAgent(ctx, f.orgID, "test", first, &PhoneDesired{}, 0); err != nil {
		t.Fatal(err)
	}
	def, err := f.store.GetDefaultPhoneNumber(ctx, f.orgID, "test")
	if err != nil {
		t.Fatalf("the first number should be the workspace default: %v", err)
	}

	job := f.seedAgent(t)
	bought := f.supply.purchaseCount()
	if err := f.converger.ConvergeAgent(ctx, f.orgID, "test", job, &PhoneDesired{}, 0); err != nil {
		t.Fatal(err)
	}
	if f.supply.purchaseCount() != bought {
		t.Fatalf("purchases %d -> %d; the job should share the default number", bought, f.supply.purchaseCount())
	}
	status, err := f.converger.CapabilityStatus(ctx, f.orgID, "test", job, true)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != StatusReady || status.Number != def.E164 {
		t.Fatalf("status = %+v, want ready on the default %s", status, def.E164)
	}
}

// TestProvisionRefusesOwnedNumber proves an explicit E.164 the supplier
// account already holds is refused, not adopted: staging and production share
// the account, so adopting by digits would hand one deployment's number to
// another. Nothing is purchased.
func TestProvisionRefusesOwnedNumber(t *testing.T) {
	f := newConvergerFixture(t)
	f.supply.owned["+12065550100"] = "pnid_other_deployment"

	_, err := f.pool.Provision(context.Background(), f.orgID, "test", provisionAttrs{E164: "+12065550100"}, 0)
	if !errors.Is(err, ErrNumberTaken) {
		t.Fatalf("provision = %v, want ErrNumberTaken", err)
	}
	if f.supply.purchaseCount() != 0 {
		t.Errorf("purchases = %d; a refused number must buy nothing", f.supply.purchaseCount())
	}
}

// TestRepairNeverReordersAPendingNumber proves a number whose order is still
// activating at Telnyx is looked up, never ordered again, when the reconciler
// re-drives its parked row; once the order lands the row settles active with
// the supplier id it is released by, and the profile asked for survives.
func TestRepairNeverReordersAPendingNumber(t *testing.T) {
	f := newConvergerFixture(t)
	ctx := context.Background()
	f.supply.slowOrders = true

	pn, err := f.pool.Provision(ctx, f.orgID, "test", provisionAttrs{AreaCode: "415", DisplayName: "Acme Dental"}, 0)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if f.supply.purchaseCount() != 1 {
		t.Fatalf("purchases = %d, want 1", f.supply.purchaseCount())
	}
	row, err := f.store.GetManagedResource(ctx, pn.ResourceID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != storage.ResourceProvisioning {
		t.Fatalf("status = %s, want provisioning while the order activates", row.Status)
	}
	var parked parkedOrder
	if err := json.Unmarshal(row.Attributes, &parked); err != nil {
		t.Fatal(err)
	}
	if !parked.OrderPlaced || parked.OrderID != "order_"+pn.E164 || parked.E164 != pn.E164 {
		t.Fatalf("parked attributes = %+v, want the placed order and its E.164", parked)
	}

	// The reconciler re-drives the parked row while the order still activates.
	for range 2 {
		row, err = f.pool.provisioning.Repair(ctx, pn.ResourceID, f.orgID, "test")
		if err != nil {
			t.Fatalf("repair while pending: %v", err)
		}
		if row.Status != storage.ResourceProvisioning {
			t.Fatalf("status = %s, want provisioning", row.Status)
		}
	}
	if f.supply.purchaseCount() != 1 {
		t.Fatalf("purchases = %d after repair; a pending order must never be placed again", f.supply.purchaseCount())
	}

	f.supply.activateOrders()
	row, err = f.pool.provisioning.Repair(ctx, pn.ResourceID, f.orgID, "test")
	if err != nil {
		t.Fatalf("repair after activation: %v", err)
	}
	if row.Status != storage.ResourceActive || len(row.ExternalRefCiphertext) == 0 {
		t.Fatalf("status = %s ref = %d bytes, want active with the supplier id", row.Status, len(row.ExternalRefCiphertext))
	}
	if f.supply.purchaseCount() != 1 {
		t.Fatalf("purchases = %d, want 1", f.supply.purchaseCount())
	}
	settled, err := f.store.GetPhoneNumberByResource(ctx, pn.ResourceID)
	if err != nil {
		t.Fatal(err)
	}
	if settled.E164 != pn.E164 || settled.AssignmentStatus != storage.PhoneAvailable {
		t.Fatalf("pool row = %s %s, want %s available", settled.E164, settled.AssignmentStatus, pn.E164)
	}
	if settled.DisplayName != "Acme Dental" {
		t.Fatalf("display name = %q; the profile asked for must survive the wait", settled.DisplayName)
	}
}

// TestRepairFailsAFailedOrder proves a parked number whose order Telnyx failed
// stops waiting: the re-drive fails the provision instead of leaving the number
// pending forever, and still orders nothing again.
func TestRepairFailsAFailedOrder(t *testing.T) {
	f := newConvergerFixture(t)
	ctx := context.Background()
	f.supply.slowOrders = true

	pn, err := f.pool.Provision(ctx, f.orgID, "test", provisionAttrs{AreaCode: "415"}, 0)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	f.supply.orderStatus = telnyxsupply.OrderFailure
	_, _ = f.pool.provisioning.Repair(ctx, pn.ResourceID, f.orgID, "test")
	row, err := f.store.GetManagedResource(ctx, pn.ResourceID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != storage.ResourceFailed {
		t.Fatalf("status = %s, want failed once the order failed", row.Status)
	}
	if f.supply.purchaseCount() != 1 {
		t.Fatalf("purchases = %d, want 1", f.supply.purchaseCount())
	}
}

// parkAndRepair provisions a number whose Telnyx order parks, applies setup to the
// fake supply, re-drives the parked row, and returns its status.
func (f *convergerFixture) parkAndRepair(t *testing.T, setup func()) string {
	t.Helper()
	ctx := context.Background()
	f.supply.slowOrders = true
	pn, err := f.pool.Provision(ctx, f.orgID, "test", provisionAttrs{AreaCode: "415"}, 0)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	setup()
	_, _ = f.pool.provisioning.Repair(ctx, pn.ResourceID, f.orgID, "test")
	row, err := f.store.GetManagedResource(ctx, pn.ResourceID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if f.supply.purchaseCount() != 1 {
		t.Fatalf("purchases = %d, want 1", f.supply.purchaseCount())
	}
	return row.Status
}

// An order status Shadway doesn't know may still become a number, so it waits.
func TestRepairWaitsOnAnUnknownOrderStatus(t *testing.T) {
	f := newConvergerFixture(t)
	if got := f.parkAndRepair(t, func() { f.supply.orderStatus = "under_review" }); got != storage.ResourceProvisioning {
		t.Fatalf("status = %s, want provisioning", got)
	}
}

// An order Telnyx no longer knows can't become a number.
func TestRepairFailsAnOrderTelnyxLost(t *testing.T) {
	f := newConvergerFixture(t)
	lost := &telnyxsupply.HTTPError{Status: http.StatusNotFound}
	if got := f.parkAndRepair(t, func() { f.supply.orderErr = lost }); got != storage.ResourceFailed {
		t.Fatalf("status = %s, want failed", got)
	}
}

// An order whose id was never recorded can't be asked about, so it waits only a
// day before failing, rather than forever.
func TestRepairStopsWaitingAfterADay(t *testing.T) {
	f := newConvergerFixture(t)
	f.supply.noOrderID = true
	if got := f.parkAndRepair(t, func() {}); got != storage.ResourceProvisioning {
		t.Fatalf("status = %s, want provisioning within the day", got)
	}
	g := newConvergerFixture(t)
	g.supply.noOrderID = true
	if got := g.parkAndRepair(t, func() { g.clock.advance(orderWait + time.Minute) }); got != storage.ResourceFailed {
		t.Fatalf("status = %s, want failed after a day", got)
	}
}
