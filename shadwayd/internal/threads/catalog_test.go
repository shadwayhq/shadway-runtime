package threads

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeCatalog names each workspace's single capability after its org, and
// refuses "org_denied".
type fakeCatalog struct {
	calls atomic.Int32
	gate  chan struct{}
}

func (c *fakeCatalog) ListCapabilities(_ context.Context, orgID, mode string, _ int, _ string) (service.CapabilityPage, error) {
	c.calls.Add(1)
	if c.gate != nil {
		<-c.gate
	}
	if orgID == "org_denied" {
		return service.CapabilityPage{}, errors.New("denied")
	}
	return service.CapabilityPage{Capabilities: []storage.Capability{
		{Name: orgID + "." + mode, Status: "active", ExecutionMode: "available"},
		{Name: "mailbox.send", Status: "active", ExecutionMode: "available"},
		{Name: "mailbox.reply", Status: "active", ExecutionMode: "available"},
		{Name: "mailbox.read_thread", Status: "active", ExecutionMode: "unavailable"},
	}}, nil
}

// testOwner connected the inbox behind testMailboxSource; testTeammate did not.
const (
	testOwner    = "act_owner"
	testTeammate = "act_teammate"
)

// fakeInboxes says testOwner connected resource mr_1 and nobody else has one.
type fakeInboxes struct{}

func (fakeInboxes) OwnedActiveResource(_ context.Context, _, _, _, actorID string) (storage.ManagedResource, error) {
	if actorID != testOwner {
		return storage.ManagedResource{}, storage.ErrNotFound
	}
	return storage.ManagedResource{ID: "mr_1"}, nil
}

func catalogService(capabilities CapabilityLister, sources SourceLister) *Service {
	return &Service{
		deps: Deps{Capabilities: capabilities, Sources: sources, Inboxes: fakeInboxes{}},
		now:  time.Now, catalog: make(map[catalogKey]catalogEntry), catalogPending: make(map[catalogKey]chan struct{}),
	}
}

func TestCatalogCacheIsWorkspaceScopedSharedAndImmutable(t *testing.T) {
	fake := &fakeCatalog{gate: make(chan struct{})}
	s := catalogService(fake, nil)
	var group sync.WaitGroup
	for range 20 {
		group.Add(1)
		go func() {
			defer group.Done()
			caps, err := s.capabilities(context.Background(), "org_1", "live")
			if err != nil || caps[0].Name != "org_1.live" {
				t.Errorf("catalog = %v, err = %v", caps, err)
			}
		}()
	}
	waitFor(t, func() bool { return fake.calls.Load() == 1 })
	close(fake.gate)
	group.Wait()
	if fake.calls.Load() != 1 {
		t.Fatalf("concurrent catalog reads = %d, want 1", fake.calls.Load())
	}
	caps, err := s.capabilities(context.Background(), "org_1", "test")
	if err != nil || caps[0].Name != "org_1.test" {
		t.Fatal("mode scope leaked")
	}
	caps, err = s.capabilities(context.Background(), "org_2", "live")
	if err != nil || caps[0].Name != "org_2.live" {
		t.Fatal("workspace scope leaked")
	}
	caps[0].Name = "mutated"
	if caps, _ := s.capabilities(context.Background(), "org_2", "live"); caps[0].Name != "org_2.live" {
		t.Fatal("cache exposed mutable state")
	}
	before := fake.calls.Load()
	for range 2 {
		if _, err := s.capabilities(context.Background(), "org_denied", "live"); err == nil {
			t.Fatal("served a failed read")
		}
	}
	if fake.calls.Load() != before+2 {
		t.Fatal("cached a failed read")
	}
}

const testMailboxSource = "src_01K2GZFA2B3C4D5E6F7GHJKMNP"

type fakeSources []storage.SourceInstance

func (f fakeSources) List(context.Context, string, string, int, string) (service.SourcePage, error) {
	return service.SourcePage{Sources: f}, nil
}

func mailboxSource(status source.Status) storage.SourceInstance {
	return storage.SourceInstance{Instance: source.Instance{
		ID: testMailboxSource, Kind: source.KindGmail, Status: status, ConnectionID: "mr_1", DisplayName: "dispatch@example.com",
	}}
}

func TestConnectedMailboxFindsOnlyActiveMailboxSources(t *testing.T) {
	publicWeb := storage.SourceInstance{Instance: source.Instance{ID: "src_public_web", Kind: "public_web", Status: source.StatusActive}}
	cases := []struct {
		name    string
		sources fakeSources
		want    *ConnectedMailbox
	}{
		{name: "active", sources: fakeSources{publicWeb, mailboxSource(source.StatusActive)}, want: &ConnectedMailbox{Source: testMailboxSource, Address: "dispatch@example.com"}},
		{name: "requires action", sources: fakeSources{publicWeb, mailboxSource(source.StatusRequiresAction)}},
		{name: "none", sources: fakeSources{publicWeb}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := catalogService(&fakeCatalog{}, tc.sources).connectedMailbox(context.Background(), "org_1", "live", testOwner)
			if err != nil {
				t.Fatal(err)
			}
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestConnectedMailboxNeverOffersATeammatesInbox(t *testing.T) {
	s := catalogService(&fakeCatalog{}, fakeSources{mailboxSource(source.StatusActive)})
	for _, actor := range []string{testTeammate, ""} {
		got, err := s.connectedMailbox(context.Background(), "org_1", "live", actor)
		if err != nil {
			t.Fatal(err)
		}
		if got != nil {
			t.Fatalf("actor %q was offered %+v, another person's inbox", actor, got)
		}
	}
}

func TestLaunchMailboxGrantsOnlyTheProposedMailbox(t *testing.T) {
	proposed := &Summary{Mailbox: &ConnectedMailbox{Source: testMailboxSource}}
	active := fakeSources{mailboxSource(source.StatusActive)}
	cases := []struct {
		name    string
		summary *Summary
		sources fakeSources
		want    *mailboxGrant
	}{
		// Unavailable actions are left out rather than failing the launch.
		{name: "proposed and still active", summary: proposed, sources: active,
			want: &mailboxGrant{Source: testMailboxSource, Capabilities: []string{"mailbox.send", "mailbox.reply"}}},
		{name: "not shown on the card", summary: &Summary{}, sources: active},
		{name: "no proposal", sources: active},
		{name: "disconnected since the proposal", summary: proposed},
		{name: "different mailbox now", summary: &Summary{Mailbox: &ConnectedMailbox{Source: "src_other_mailbox"}}, sources: active},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := catalogService(&fakeCatalog{}, tc.sources).launchMailbox(context.Background(), "org_1", "live", testOwner, tc.summary)
			if err != nil {
				t.Fatal(err)
			}
			if (got == nil) != (tc.want == nil) || (got != nil && (got.Source != tc.want.Source || !slices.Equal(got.Capabilities, tc.want.Capabilities))) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLaunchRequestsGrantMailbox(t *testing.T) {
	draft := draftFor(invoiceJob(), nil)
	grant := &mailboxGrant{Source: testMailboxSource, Capabilities: []string{"mailbox.send", "mailbox.reply"}}
	agent, mandate := launchRequests("thr_1", draft, "test/model", "client-msg-1", grant, nil, false)
	// The starter's inbox replaces the platform sender the draft asked for.
	want := []string{"mailbox.send", "mailbox.reply"}
	if !slices.Equal(agent.Capabilities, want) || !slices.Equal(*mandate.Authority.Capabilities, want) {
		t.Fatalf("agent = %v, authority = %v", agent.Capabilities, *mandate.Authority.Capabilities)
	}
	if mandate.Authority.Approval != nil {
		t.Fatalf("launch fixed what asks first: %+v; the workspace's rules decide that live", *mandate.Authority.Approval)
	}
	if sources := *mandate.Authority.Sources; len(sources) != 1 || sources[0].Source != testMailboxSource {
		t.Fatalf("sources = %+v", sources)
	}
	if agent.ManagedBy != "composer" || agent.Kind != "adhoc" || mandate.Metadata["thread_id"] != "thr_1" {
		t.Fatalf("agent = %+v, metadata = %v", agent, mandate.Metadata)
	}
	if !slices.Equal(draft.Capabilities, []string{"email.send"}) {
		t.Fatal("launch mutated the saved draft")
	}
	if _, plain := launchRequests("thr_1", draft, "test/model", "", nil, nil, false); plain.Authority.Sources != nil ||
		slices.ContainsFunc(*plain.Authority.Capabilities, func(c string) bool { return c == "mailbox.send" }) {
		t.Fatalf("launch without a mailbox granted one: %+v", plain.Authority)
	}
}

func TestWithMailboxLeavesOneWayToSend(t *testing.T) {
	cases := []struct {
		name  string
		grant *mailboxGrant
		want  []string
	}{
		{name: "no inbox keeps the platform sender", want: []string{"email.send", "browser.run"}},
		{name: "inbox replaces it", grant: &mailboxGrant{Capabilities: []string{"mailbox.send", "mailbox.reply"}},
			want: []string{"browser.run", "mailbox.send", "mailbox.reply"}},
		{name: "reply only keeps it", grant: &mailboxGrant{Capabilities: []string{"mailbox.reply"}},
			want: []string{"email.send", "browser.run", "mailbox.reply"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := []string{"email.send", "browser.run"}
			got := withMailbox(in, tc.grant)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if !slices.Equal(in, []string{"email.send", "browser.run"}) {
				t.Fatal("aliased the input")
			}
		})
	}
}

// offGrants turns off mailbox.send's add-on and fails the check for
// mailbox.reply outright.
type offGrants struct{}

func (offGrants) CheckCapabilityGrant(_ context.Context, _, _, name string) error {
	switch name {
	case "mailbox.send":
		return &service.CapabilityAvailabilityError{Name: name, Reason: service.CapabilityNotEnabled}
	case "mailbox.reply":
		return errors.New("database unavailable")
	}
	return nil
}

// TestAServiceTheWorkspaceHasntTurnedOnIsOfferedAsUnavailable proves the chat
// plans with the same add-on check a start runs, so it never starts a job
// the start would refuse; a failed check leaves the service offered.
func TestAServiceTheWorkspaceHasntTurnedOnIsOfferedAsUnavailable(t *testing.T) {
	s := catalogService(&fakeCatalog{}, nil)
	s.deps.Grants = offGrants{}
	s.log = slog.New(slog.DiscardHandler)
	caps, err := s.capabilities(context.Background(), "org_1", "live")
	if err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, c := range turnCatalog(caps) {
		offered[c.Name] = c.Available
	}
	if offered["mailbox.send"] || !offered["mailbox.reply"] || !offered["org_1.live"] {
		t.Fatalf("offered = %v", offered)
	}
}
