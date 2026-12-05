package service_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// addonWorld is an in-memory tenant: entitlements, managed resources and the
// phone pool, plus a record of the lifecycle calls the service made.
type addonWorld struct {
	ents      map[string]storage.Entitlement
	resources []storage.ManagedResource
	phones    map[string]storage.PhoneNumber
	grants    []string
	ends      []string
	syncs     int
	repaired  []string
	released  []string
}

func newAddonWorld() *addonWorld {
	return &addonWorld{ents: map[string]storage.Entitlement{}, phones: map[string]storage.PhoneNumber{}}
}

func (w *addonWorld) GetEntitlement(_ context.Context, _, _, addon string) (storage.Entitlement, error) {
	ent, ok := w.ents[addon]
	if !ok {
		return storage.Entitlement{}, storage.ErrNotFound
	}
	return ent, nil
}

func (w *addonWorld) ListManagedResources(_ context.Context, _, _ string, f storage.ManagedResourceFilter, limit int32, _ *time.Time, _ *string) ([]storage.ManagedResource, error) {
	var out []storage.ManagedResource
	for _, r := range w.resources {
		if slices.Contains(f.ResourceTypes, r.ResourceType) && slices.Contains(f.Statuses, r.Status) {
			out = append(out, r)
		}
	}
	if len(out) > int(limit) {
		out = out[:limit]
	}
	return out, nil
}

func (w *addonWorld) GetPhoneNumber(_ context.Context, id, _, _ string) (storage.PhoneNumber, error) {
	pn, ok := w.phones[id]
	if !ok {
		return storage.PhoneNumber{}, storage.ErrNotFound
	}
	return pn, nil
}

func (w *addonWorld) ListPhoneNumbers(_ context.Context, _, _ string, statuses []string, _ int32, _ *time.Time, _ *string) ([]storage.PhoneNumber, error) {
	var out []storage.PhoneNumber
	for _, pn := range w.phones {
		if slices.Contains(statuses, pn.AssignmentStatus) {
			out = append(out, pn)
		}
	}
	return out, nil
}

// Provision is idempotent on the key, like the real service: a replay returns
// the existing row in whatever state it reached.
func (w *addonWorld) Provision(_ context.Context, _, _ string, spec provisioning.ProvisionSpec) (storage.ManagedResource, error) {
	for _, r := range w.resources {
		if r.IdempotencyKey == spec.IdempotencyKey {
			return r, nil
		}
	}
	r := storage.ManagedResource{
		ID: "mres_" + spec.IdempotencyKey, ResourceType: spec.ResourceType, IdempotencyKey: spec.IdempotencyKey,
		Status: storage.ResourceActive, Attributes: spec.Attributes,
	}
	w.resources = append(w.resources, r)
	return r, nil
}

func (w *addonWorld) Repair(_ context.Context, id, _, _ string) (storage.ManagedResource, error) {
	w.repaired = append(w.repaired, id)
	return w.setStatus(id, storage.ResourceActive), nil
}

func (w *addonWorld) Release(_ context.Context, id, _, _ string) (storage.ManagedResource, error) {
	w.released = append(w.released, id)
	return w.setStatus(id, storage.ResourceReleased), nil
}

func (w *addonWorld) setStatus(id, status string) storage.ManagedResource {
	for i := range w.resources {
		if w.resources[i].ID == id {
			w.resources[i].Status = status
			return w.resources[i]
		}
	}
	return storage.ManagedResource{}
}

func (w *addonWorld) service(selfServe []string, available ...string) *service.Addons {
	return service.NewAddons(service.AddonsDeps{
		Store: w, Provisioner: w,
		Grant: func(_ context.Context, _, _, addon, plan string) error {
			w.grants = append(w.grants, addon+":"+plan)
			w.ents[addon] = storage.Entitlement{Addon: addon, Status: storage.EntitlementActive}
			return nil
		},
		End: func(_ context.Context, _, _, addon string) error {
			w.ends = append(w.ends, addon)
			w.ents[addon] = storage.Entitlement{Addon: addon, Status: storage.EntitlementEnded}
			return nil
		},
		SyncCatalog: func(context.Context, string, string) error {
			w.syncs++
			return nil
		},
		Available: func(addon string) bool { return slices.Contains(available, addon) },
		SelfServe: selfServe,
	})
}

func TestAddons_ListReportsEveryAddonOff(t *testing.T) {
	w := newAddonWorld()
	states, err := w.service([]string{"phone"}, "phone").List(context.Background(), "org", "live")
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 6 {
		t.Fatalf("got %d add-ons, want 6", len(states))
	}
	for _, st := range states {
		if st.Status != service.AddonOff || st.Ready {
			t.Errorf("%s: status %q ready %v, want off and not ready", st.Name, st.Status, st.Ready)
		}
		wantSelfServe := st.Name == "phone"
		if st.SelfServe != wantSelfServe || st.Available != wantSelfServe {
			t.Errorf("%s: self_serve %v available %v, want %v", st.Name, st.SelfServe, st.Available, wantSelfServe)
		}
	}
}

func TestAddons_EnableRefusals(t *testing.T) {
	cases := []struct {
		name      string
		addon     string
		selfServe []string
		available []string
		suspended bool
		wantErr   error
	}{
		{name: "unknown", addon: "fax", selfServe: []string{"phone"}, available: []string{"phone"}, wantErr: service.ErrAddonUnknown},
		{name: "not self-serve", addon: "phone", available: []string{"phone"}, wantErr: service.ErrAddonNotSelfServe},
		{name: "no provider", addon: "phone", selfServe: []string{"phone"}, wantErr: service.ErrAddonUnavailable},
		{name: "suspended", addon: "phone", selfServe: []string{"phone"}, available: []string{"phone"}, suspended: true, wantErr: service.ErrAddonSuspended},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newAddonWorld()
			if tc.suspended {
				w.ents[tc.addon] = storage.Entitlement{Addon: tc.addon, Status: storage.EntitlementSuspended}
			}
			_, err := w.service(tc.selfServe, tc.available...).Enable(context.Background(), "org", "live", tc.addon)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(w.grants) != 0 {
				t.Fatalf("granted %v on a refused enable", w.grants)
			}
		})
	}
}

func TestAddons_EnablePhoneNeedsANumberUntilOneExists(t *testing.T) {
	w := newAddonWorld()
	svc := w.service([]string{"phone"}, "phone")
	st, err := svc.Enable(context.Background(), "org", "live", "phone")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.grants, []string{"phone:self_serve"}) || w.syncs != 1 {
		t.Fatalf("grants %v syncs %d, want one self-serve grant and one catalog sync", w.grants, w.syncs)
	}
	if st.Status != service.AddonOn || st.Ready || st.Setup != service.AddonSetupAddPhoneNumber {
		t.Fatalf("state %+v, want on and waiting for a number", st)
	}

	w.phones["pn_1"] = storage.PhoneNumber{ID: "pn_1", E164: "+14155550100", AssignmentStatus: storage.PhoneAvailable}
	st, err = svc.Get(context.Background(), "org", "live", "phone")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Ready || st.Setup != "" {
		t.Fatalf("state %+v, want ready once a number exists", st)
	}

	// Enabling again is a no-op, not a second grant.
	if _, err := svc.Enable(context.Background(), "org", "live", "phone"); err != nil {
		t.Fatal(err)
	}
	if len(w.grants) != 1 {
		t.Fatalf("grants %v, want the re-enable to be a no-op", w.grants)
	}
}

func TestAddons_ReenableRepairsSuspendedResources(t *testing.T) {
	w := newAddonWorld()
	w.ents["mailbox"] = storage.Entitlement{Addon: "mailbox", Status: storage.EntitlementEnded}
	w.resources = []storage.ManagedResource{{ID: "mres_inbox", ResourceType: "email_inbox", Status: storage.ResourceSuspended}}

	st, err := w.service([]string{"mailbox"}, "mailbox").Enable(context.Background(), "org", "live", "mailbox")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.repaired, []string{"mres_inbox"}) {
		t.Fatalf("repaired %v, want the suspended inbox", w.repaired)
	}
	if !st.Ready {
		t.Fatalf("state %+v, want ready with the inbox back", st)
	}
}

func TestAddons_Disable(t *testing.T) {
	w := newAddonWorld()
	svc := w.service([]string{"browser"}, "browser")
	if _, err := svc.Disable(context.Background(), "org", "live", "browser"); err != nil {
		t.Fatal(err)
	}
	if len(w.ends) != 0 {
		t.Fatalf("ended %v, want disabling an off add-on to be a no-op", w.ends)
	}

	w.ents["browser"] = storage.Entitlement{Addon: "browser", Status: storage.EntitlementActive}
	st, err := svc.Disable(context.Background(), "org", "live", "browser")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.ends, []string{"browser"}) || st.Status != service.AddonOff {
		t.Fatalf("ends %v state %+v, want one end and off", w.ends, st)
	}
}

func TestAddons_SetSendingNumber(t *testing.T) {
	w := newAddonWorld()
	w.phones["pn_live"] = storage.PhoneNumber{ID: "pn_live", E164: "+14155550100", AssignmentStatus: storage.PhoneAssigned}
	w.phones["pn_gone"] = storage.PhoneNumber{ID: "pn_gone", E164: "+14155550199", AssignmentStatus: storage.PhoneReleased}
	svc := w.service([]string{"sms"}, "sms")
	ctx := context.Background()

	if _, err := svc.SetSendingNumber(ctx, "org", "live", "pn_live"); !errors.Is(err, service.ErrAddonNotEnabled) {
		t.Fatalf("err = %v, want ErrAddonNotEnabled while sms is off", err)
	}

	// Granting sms provisions an unbound sender, so it reads as on but not ready.
	w.ents["sms"] = storage.Entitlement{Addon: "sms", Status: storage.EntitlementActive}
	w.resources = []storage.ManagedResource{{ID: "mres_unbound", ResourceType: "sms_sender", Status: storage.ResourceActive, Attributes: []byte(`{"routing":"unbound"}`)}}
	st, err := svc.Get(ctx, "org", "live", "sms")
	if err != nil {
		t.Fatal(err)
	}
	if st.Ready || st.Setup != service.AddonSetupChooseSendingNumber {
		t.Fatalf("state %+v, want waiting for a sending number", st)
	}

	if _, err := svc.SetSendingNumber(ctx, "org", "live", "pn_gone"); !errors.Is(err, service.ErrPhoneNumberNotUsable) {
		t.Fatalf("err = %v, want ErrPhoneNumberNotUsable for a released number", err)
	}
	if _, err := svc.SetSendingNumber(ctx, "org", "live", "pn_missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound for another tenant's number", err)
	}

	st, err = svc.SetSendingNumber(ctx, "org", "live", "pn_live")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Ready || st.SendingNumber != "+14155550100" {
		t.Fatalf("state %+v, want ready and sending from the chosen number", st)
	}
	if !slices.Equal(w.released, []string{"mres_unbound"}) {
		t.Fatalf("released %v, want only the unbound sender", w.released)
	}
}
