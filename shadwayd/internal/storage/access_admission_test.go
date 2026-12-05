package storage

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

func TestAdmissionTransactions(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	email := strings.ToLower(ids.New("email")) + "@example.com"
	hash := sha256.Sum256([]byte(ids.New("token")))
	if err := s.RequestAccess(ctx, email, "Supplier onboarding", ids.New("bucket")); err != nil {
		t.Fatal(err)
	}
	var requestID string
	if err := s.pool.QueryRow(ctx, `select id from access_requests where email=$1`, email).Scan(&requestID); err != nil {
		t.Fatal(err)
	}
	inv, err := s.CreateInvitation(ctx, requestID, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	identity := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Test", OrganizationRole: "org:admin"}
	if _, err = s.ResolveFederatedPrincipal(ctx, "clerk", identity.OrganizationID, identity.UserID, "", "", "live", "2026-08-12"); !errors.Is(err, ErrAccessRequired) {
		t.Fatalf("unauthorized provision: %v", err)
	}
	if _, err = s.Admit(ctx, identity, "", "wrong@example.com", hash[:], "invite_only", "2026-08-12", AdmissionGrants{}); !errors.Is(err, ErrInvitationInvalid) {
		t.Fatalf("wrong email: %v", err)
	}
	if _, err = s.LookupInvitation(ctx, hash[:]); err != nil {
		t.Fatal("bad attempt consumed invitation", err)
	}
	var wg sync.WaitGroup
	results := make(chan FederatedPrincipal, 8)
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := s.Admit(ctx, identity, "", email, hash[:], "invite_only", "2026-08-12", AdmissionGrants{})
			results <- p
			failures <- err
		}()
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	var org string
	for p := range results {
		if org != "" && p.OrgID != org {
			t.Fatal("duplicate workspace")
		}
		org = p.OrgID
	}
	if _, err = s.LookupInvitation(ctx, hash[:]); !errors.Is(err, ErrInvitationInvalid) {
		t.Fatalf("consumed lookup: %v", err)
	}
	other := identity
	other.UserID = ids.New("other")
	other.OrganizationID = ids.New("otherorg")
	if _, err = s.Admit(ctx, other, "", email, hash[:], "invite_only", "2026-08-12", AdmissionGrants{}); !errors.Is(err, ErrInvitationInvalid) {
		t.Fatalf("replay: %v", err)
	}
	var status, accepted string
	if err = s.pool.QueryRow(ctx, `select status from access_requests where id=$1`, requestID).Scan(&status); err != nil || status != "joined" {
		t.Fatalf("status %s err %v", status, err)
	}
	if err = s.pool.QueryRow(ctx, `select accepted_by from invitations where id=$1`, inv.ID).Scan(&accepted); err != nil || accepted != identity.UserID {
		t.Fatalf("accepted %s err %v", accepted, err)
	}
	if err = s.RequestAccess(ctx, email, "Overwrite", ids.New("bucket")); err != nil {
		t.Fatal(err)
	}
	var reason string
	_ = s.pool.QueryRow(ctx, `select reason from access_requests where id=$1`, requestID).Scan(&reason)
	if reason != "Supplier onboarding" {
		t.Fatal("duplicate overwrote reason")
	}
	// Authentication alone never adds a member; only admission does.
	other.OrganizationID = identity.OrganizationID
	if _, err = s.ResolveFederatedPrincipal(ctx, "clerk", identity.OrganizationID, other.UserID, "", "", "live", "2026-08-12"); !errors.Is(err, ErrAccessRequired) {
		t.Fatalf("auth added a member: %v", err)
	}
}

func TestAdmissionMemberJoinsExistingWorkspace(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Team", OrganizationRole: "org:admin"}
	workspace, err := s.Admit(ctx, owner, "", "owner@example.com", nil, "open", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	// A plain member joins even with registration disabled and no invitation.
	member := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: owner.OrganizationID, OrganizationRole: "org:member"}
	joined, err := s.Admit(ctx, member, "", "member@example.com", nil, "disabled", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	if joined.OrgID != workspace.OrgID || joined.ActorID == workspace.ActorID {
		t.Fatalf("joined=%+v workspace=%+v", joined, workspace)
	}
	again, err := s.Admit(ctx, member, "", "member@example.com", nil, "disabled", "2026-08-12", AdmissionGrants{})
	if err != nil || again != joined {
		t.Fatalf("rejoin=%+v %v", again, err)
	}
	resolved, err := s.ResolveFederatedPrincipal(ctx, "clerk", owner.OrganizationID, member.UserID, "", "", "live", "2026-08-12")
	if err != nil || resolved != joined {
		t.Fatalf("resolved=%+v %v", resolved, err)
	}
	if org, err := s.AdmissionOrganization(ctx, member.UserID, owner.OrganizationID); err != nil || org != owner.OrganizationID {
		t.Fatalf("admission org=%q %v", org, err)
	}
}

func TestAdmissionNonAdminCannotCreateWorkspace(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	member := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "New", OrganizationRole: "org:member"}
	if _, err := s.Admit(ctx, member, "", "member@example.com", nil, "open", "2026-08-12", AdmissionGrants{}); !errors.Is(err, ErrAccessRequired) {
		t.Fatalf("member created a workspace: %v", err)
	}
}

func TestAdmissionUserInOneWorkspaceJoinsAnother(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	user := ids.New("user")
	first := sessionauth.Identity{UserID: user, OrganizationID: ids.New("clerkorg"), OrganizationName: "A", OrganizationRole: "org:admin"}
	a, err := s.Admit(ctx, first, "", "user@example.com", nil, "open", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	ownerB := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "B", OrganizationRole: "org:admin"}
	b, err := s.Admit(ctx, ownerB, "", "b@example.com", nil, "open", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	second := sessionauth.Identity{UserID: user, OrganizationID: ownerB.OrganizationID, OrganizationRole: "org:member"}
	joined, err := s.Admit(ctx, second, "", "user@example.com", nil, "invite_only", "2026-08-12", AdmissionGrants{})
	if err != nil || joined.OrgID != b.OrgID {
		t.Fatalf("join B=%+v %v", joined, err)
	}
	if org, err := s.AdmissionOrganization(ctx, user, first.OrganizationID); err != nil || org != first.OrganizationID {
		t.Fatalf("active org A=%q %v", org, err)
	}
	// Still one first admission: an admitted user cannot create a third workspace.
	third := sessionauth.Identity{UserID: user, OrganizationID: ids.New("clerkorg"), OrganizationName: "C", OrganizationRole: "org:admin"}
	if _, err := s.Admit(ctx, third, "", "user@example.com", nil, "open", "2026-08-12", AdmissionGrants{}); !errors.Is(err, ErrAccessRequired) {
		t.Fatalf("second workspace created: %v", err)
	}
	if a.OrgID == b.OrgID {
		t.Fatal("workspaces collapsed")
	}
}
func TestAdmissionExpiryIgnoreAndPolicy(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for _, scenario := range []string{"expired", "ignored", "disabled", "open"} {
		t.Run(scenario, func(t *testing.T) {
			email := strings.ToLower(ids.New("email")) + "@example.com"
			hash := sha256.Sum256([]byte(ids.New("token")))
			if err := s.RequestAccess(ctx, email, "Test", ids.New("bucket")); err != nil {
				t.Fatal(err)
			}
			var id string
			_ = s.pool.QueryRow(ctx, `select id from access_requests where email=$1`, email).Scan(&id)
			inv, err := s.CreateInvitation(ctx, id, hash[:])
			if err != nil {
				t.Fatal(err)
			}
			mode := "invite_only"
			switch scenario {
			case "expired":
				_, err = s.pool.Exec(ctx, `update invitations set expires_at=$2 where id=$1`, inv.ID, time.Now().Add(-time.Hour))
			case "ignored":
				err = s.IgnoreAccessRequest(ctx, id)
			case "disabled":
				mode = "disabled"
			case "open":
				mode = "open"
			}
			if err != nil {
				t.Fatal(err)
			}
			identity := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Test", OrganizationRole: "org:admin"}
			var token []byte
			if scenario != "open" {
				token = hash[:]
			}
			_, err = s.Admit(ctx, identity, "", email, token, mode, "2026-08-12", AdmissionGrants{})
			if scenario == "open" && err != nil {
				t.Fatal(err)
			}
			if scenario != "open" && err == nil {
				t.Fatal("unexpected admission")
			}
		})
	}
}

func TestAdmissionGrants(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cases := []struct {
		name        string
		grants      AdmissionGrants
		wantPlan    billingplan.Name
		wantMailbox bool
	}{
		{name: "sandbox with mailbox", grants: AdmissionGrants{Plan: billingplan.Sandbox, Addons: []string{"mailbox"}}, wantPlan: billingplan.Sandbox, wantMailbox: true},
		{name: "developer", grants: AdmissionGrants{Plan: billingplan.Developer}, wantPlan: billingplan.Developer},
		{name: "no plan", grants: AdmissionGrants{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			email := strings.ToLower(ids.New("owner")) + "@example.com"
			tc.grants.RecipientEmail = email
			identity := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Test", OrganizationRole: "org:admin"}
			principal, err := s.Admit(ctx, identity, "", email, nil, "open", "2026-08-12", tc.grants)
			if err != nil {
				t.Fatal(err)
			}
			// A returning member resolves to the same workspace without
			// re-running grants.
			again, err := s.Admit(ctx, identity, "", email, nil, "open", "2026-08-12", tc.grants)
			if err != nil || again != principal {
				t.Fatalf("re-admit=%+v %v", again, err)
			}
			allowed, err := s.RecipientPermitted(ctx, principal.OrgID, "email", email)
			if err != nil || !allowed {
				t.Fatalf("admission email not trusted: %v %v", allowed, err)
			}
			plan, err := s.GetPlanEntitlement(ctx, principal.OrgID)
			switch {
			case tc.wantPlan == "" && !errors.Is(err, ErrNotFound):
				t.Fatalf("unexpected plan %+v %v", plan, err)
			case tc.wantPlan != "" && (err != nil || plan.Plan != tc.wantPlan):
				t.Fatalf("plan=%+v %v", plan, err)
			}
			if tc.wantPlan == billingplan.Sandbox && plan.SandboxActivatedAt == nil {
				t.Fatal("sandbox activated without an owner anchor")
			}
			ent, err := s.GetEntitlement(ctx, principal.OrgID, "live", "mailbox")
			if tc.wantMailbox != (err == nil && ent.Status == EntitlementActive) {
				t.Fatalf("mailbox=%+v %v", ent, err)
			}
		})
	}
}

func TestAccessRequestRateLimitAndNonAdminProvisioning(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	bucket := ids.New("bucket")
	for i := 0; i < 5; i++ {
		if err := s.RequestAccess(ctx, strings.ToLower(ids.New("email"))+"@example.com", "Test", bucket); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RequestAccess(ctx, "rate-limit@example.com", "Test", bucket); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("sixth request: %v", err)
	}
	identity := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Test", OrganizationRole: "org:member"}
	if _, err := s.Admit(ctx, identity, "", "other@example.com", nil, "open", "2026-08-12", AdmissionGrants{}); !errors.Is(err, ErrAccessRequired) {
		t.Fatalf("ordinary member provisioned org: %v", err)
	}
}

func TestAdmissionGrantsMailboxToWorkspaceAdmittedWithout(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Early", OrganizationRole: "org:admin"}
	workspace, err := s.Admit(ctx, owner, "", "owner@example.com", nil, "open", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetEntitlement(ctx, workspace.OrgID, "live", "mailbox"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mailbox before grants were on: %v", err)
	}
	// Grants turned on later: the next pass through admission adds it.
	if _, err := s.Admit(ctx, owner, "", "owner@example.com", nil, "open", "2026-08-12", AdmissionGrants{Addons: []string{"mailbox"}}); err != nil {
		t.Fatal(err)
	}
	ent, err := s.GetEntitlement(ctx, workspace.OrgID, "live", "mailbox")
	if err != nil || ent.Status != EntitlementActive {
		t.Fatalf("mailbox not granted on re-admission: %+v %v", ent, err)
	}
	// An admin turning it off is respected on later admissions.
	pool := dbtest.Pool(t)
	if _, err := pool.Exec(ctx, `update entitlements set status = 'ended' where org_id = $1 and addon = 'mailbox'`, workspace.OrgID); err != nil {
		t.Fatal(err)
	}
	member := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: owner.OrganizationID, OrganizationRole: "org:member"}
	if _, err := s.Admit(ctx, member, "", "member@example.com", nil, "open", "2026-08-12", AdmissionGrants{Addons: []string{"mailbox"}}); err != nil {
		t.Fatal(err)
	}
	ent, err = s.GetEntitlement(ctx, workspace.OrgID, "live", "mailbox")
	if err != nil || ent.Status == EntitlementActive {
		t.Fatalf("an ended mailbox add-on came back: %+v %v", ent, err)
	}
}

// TestAdmissionNamesPeople proves rules and decisions show a person's name,
// not their Clerk user id: admission stores the name, falls back to the
// email, and a later admission with a name replaces the fallback.
func TestAdmissionNamesPeople(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Team", OrganizationRole: "org:admin"}
	workspace, err := s.Admit(ctx, owner, "Maya Chen", "maya@example.com", nil, "open", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	member := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: owner.OrganizationID, OrganizationRole: "org:member"}
	if _, err := s.Admit(ctx, member, "", "marcus@example.com", nil, "open", "2026-08-12", AdmissionGrants{}); err != nil {
		t.Fatal(err)
	}
	names, err := s.PersonNames(ctx, workspace.OrgID, []string{owner.UserID, member.UserID})
	if err != nil {
		t.Fatal(err)
	}
	if names[owner.UserID] != "Maya Chen" || names[member.UserID] != "marcus@example.com" {
		t.Fatalf("names = %v", names)
	}
	if _, err := s.Admit(ctx, member, "Marcus Hill", "marcus@example.com", nil, "open", "2026-08-12", AdmissionGrants{}); err != nil {
		t.Fatal(err)
	}
	if names, err = s.PersonNames(ctx, workspace.OrgID, []string{member.UserID}); err != nil || names[member.UserID] != "Marcus Hill" {
		t.Fatalf("names after rename = %v %v", names, err)
	}
}

// TestUnnamedPeopleBackfill proves the names backfill finds a person still
// named by their user id, and that renaming them takes them off the list.
func TestUnnamedPeopleBackfill(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Team", OrganizationRole: "org:admin"}
	// No name and no email leaves the user id, as admission did before.
	workspace, err := s.Admit(ctx, owner, "", "", nil, "open", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	unnamed := func() bool {
		t.Helper()
		people, err := s.UnnamedPeople(ctx, "clerk")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range people {
			if p.ActorID == workspace.ActorID && p.UserID == owner.UserID {
				return true
			}
		}
		return false
	}
	if !unnamed() {
		t.Fatal("person named by their user id is not listed")
	}
	if err := s.RenamePerson(ctx, workspace.ActorID, "Maya Chen"); err != nil {
		t.Fatal(err)
	}
	if unnamed() {
		t.Fatal("renamed person is still listed")
	}
}

// TestGrantMissingAdmissionAddons proves workspaces admitted before an add-on
// joined the admission list gain it, and that one an admin ended stays ended.
func TestGrantMissingAdmissionAddons(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	fresh := seedOrg(t, s)
	ended := seedOrg(t, s)
	if _, err := s.GrantEntitlement(ctx, ended, "live", "phone", "beta-standard", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetEntitlementStatus(ctx, ended, "live", "phone", EntitlementEnded); err != nil {
		t.Fatal(err)
	}

	changed, err := s.GrantMissingAdmissionAddons(ctx, []string{"phone", "browser"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(changed, fresh) || !slices.Contains(changed, ended) {
		t.Errorf("changed = %v, want both workspaces (ended still lacked browser)", changed)
	}
	for _, addon := range []string{"phone", "browser"} {
		e, err := s.GetEntitlement(ctx, fresh, "live", addon)
		if err != nil || e.Status != EntitlementActive {
			t.Errorf("fresh %s = %+v, %v; want active", addon, e, err)
		}
	}
	if e, err := s.GetEntitlement(ctx, ended, "live", "phone"); err != nil || e.Status != EntitlementEnded {
		t.Errorf("ended phone = %+v, %v; want it left ended", e, err)
	}

	again, err := s.GrantMissingAdmissionAddons(ctx, []string{"phone", "browser"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(again, fresh) || slices.Contains(again, ended) {
		t.Errorf("second run changed %v; it should be a no-op", again)
	}
}
