package inbound

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/sms"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/smsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeIntakeStore struct {
	number      storage.PhoneNumber
	own         bool
	started     int
	existing    string
	linked      []string
	raised      []storage.AttentionRaise
	itemCreated bool
}

func (f *fakeIntakeStore) GetPhoneNumber(context.Context, string, string, string) (storage.PhoneNumber, error) {
	return f.number, nil
}

func (f *fakeIntakeStore) GetOrganization(context.Context, string) (storage.Organization, error) {
	return storage.Organization{Name: "Acme Plumbing"}, nil
}

func (f *fakeIntakeStore) GetMandate(_ context.Context, id, _, _ string) (storage.Mandate, error) {
	return storage.Mandate{ID: id, AgentID: "agt_1"}, nil
}

func (f *fakeIntakeStore) OrganizationActor(context.Context, string, string, string) (string, error) {
	return "act_org", nil
}

func (f *fakeIntakeStore) FindMandateByOrigin(context.Context, string, string, string) (string, error) {
	if f.existing == "" {
		return "", storage.ErrNotFound
	}
	return f.existing, nil
}

func (f *fakeIntakeStore) CountIntakeJobsSince(context.Context, string, string, time.Time) (int, error) {
	return f.started, nil
}

func (f *fakeIntakeStore) IsWorkspaceNumber(context.Context, string) (bool, error) { return f.own, nil }

func (f *fakeIntakeStore) ListContactOpenJobs(context.Context, string, string, string) ([]storage.ContactJob, error) {
	return []storage.ContactJob{{MandateID: "mnd_open", Objective: "Fix the water heater"}}, nil
}

func (f *fakeIntakeStore) LinkConversationJob(_ context.Context, _ storage.Conversation, mandateID, role string, _ time.Time) error {
	f.linked = append(f.linked, mandateID+":"+role)
	return nil
}

func (f *fakeIntakeStore) LatestMandateRun(_ context.Context, id string) (storage.MandateRun, error) {
	return storage.MandateRun{TaskID: id}, nil
}

func (f *fakeIntakeStore) RaiseAttention(_ context.Context, r storage.AttentionRaise) (storage.AttentionItem, bool, error) {
	f.raised = append(f.raised, r)
	return storage.AttentionItem{ID: "att_1"}, f.itemCreated, nil
}

type fakeCreator struct {
	got []service.NewMandate
	err error
}

func (f *fakeCreator) CreateMandate(_ context.Context, _, _, _ string, n service.NewMandate) (storage.Mandate, error) {
	f.got = append(f.got, n)
	return storage.Mandate{ID: "mnd_intake"}, f.err
}

func intakeMessage() Message {
	msg := inboundMessage("My water heater is leaking again", "")
	return Message{
		Conversation: storage.Conversation{ID: "cnv_1", OrgID: "org_1", Mode: "test", ContactID: "ctc_1",
			PhoneNumberID: "pn_1", ContactAddress: "+14155552671", WorkspaceAddress: "+14155550199"},
		Identity: storage.ContactIdentity{Status: storage.IdentityClaimed},
		Message:  msg,
	}
}

func assignedNumber() storage.PhoneNumber {
	return storage.PhoneNumber{ID: "pn_1", AssignedAgentID: "agt_1", AssignmentStatus: storage.PhoneAssigned}
}

func newIntake(store *fakeIntakeStore, jobs *fakeCreator) (*IntakeStep, *fakeRecorder) {
	rec := &fakeRecorder{}
	return &IntakeStep{Jobs: jobs, Store: store, Recorder: rec, Clock: fixedClock{now: now},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, rec
}

func TestIntakeOpensANarrowJobOnTheText(t *testing.T) {
	store := &fakeIntakeStore{number: assignedNumber()}
	jobs := &fakeCreator{}
	step, rec := newIntake(store, jobs)
	out, handled, err := step.Handle(context.Background(), intakeMessage())
	if err != nil || !handled || out.MandateID != "mnd_intake" || out.Disposition != DispositionIntake || out.Deliver {
		t.Fatalf("out=%+v handled=%v err=%v", out, handled, err)
	}
	n := jobs.got[0]
	if n.AgentID != "agt_1" || n.PendingWake == nil || n.PendingWake.Data["kind"] != KindReceived {
		t.Errorf("mandate = %+v, want the number's agent starting on the text", n)
	}
	caps := *n.Authority.Capabilities
	if len(caps) != 5 || slices.Contains(caps, sms.ActionSend) || !slices.Contains(*n.Authority.ProhibitedActions, sms.ActionSend) {
		t.Errorf("capabilities = %v prohibited = %v", caps, *n.Authority.ProhibitedActions)
	}
	if n.Authority.Approval == nil || !slices.Contains(*n.Authority.Approval.RequiredFor, sms.ActionOpenJob) {
		t.Error("an unverified sender's open_job must need approval")
	}
	if strings.Contains(n.Objective, "leaking") {
		t.Errorf("the contact's words reached the signed objective: %q", n.Objective)
	}
	if n.Metadata[smsbind.MetaRole] != smsbind.RoleIntake || n.Metadata[smsbind.MetaOrigin] != "inbound:cmsg_1" {
		t.Errorf("metadata = %v", n.Metadata)
	}
	joined := strings.Join(n.Guidance, " ")
	if !strings.Contains(joined, "Acme Plumbing") || !strings.Contains(joined, "mnd_open") || !strings.Contains(joined, "NOT been verified") {
		t.Errorf("guidance = %v", n.Guidance)
	}
	if len(store.linked) != 1 || store.linked[0] != "mnd_intake:intake" || len(rec.events) != 1 {
		t.Errorf("linked = %v, recorded %d", store.linked, len(rec.events))
	}
}

func TestIntakeRetryReusesTheJob(t *testing.T) {
	store := &fakeIntakeStore{number: assignedNumber(), existing: "mnd_earlier"}
	jobs := &fakeCreator{}
	step, _ := newIntake(store, jobs)
	out, handled, err := step.Handle(context.Background(), intakeMessage())
	if err != nil || !handled || out.MandateID != "mnd_earlier" || len(jobs.got) != 0 {
		t.Errorf("out=%+v created=%d; a retry must not open a second job", out, len(jobs.got))
	}
}

func TestIntakeDeclines(t *testing.T) {
	cases := map[string]struct {
		mutate func(*fakeIntakeStore, *Message, *fakeCreator)
	}{
		"no agent":         {mutate: func(s *fakeIntakeStore, _ *Message, _ *fakeCreator) { s.number.AssignedAgentID = "" }},
		"pooled number":    {mutate: func(s *fakeIntakeStore, _ *Message, _ *fakeCreator) { s.number.AssignmentStatus = "available" }},
		"group thread":     {mutate: func(_ *fakeIntakeStore, m *Message, _ *fakeCreator) { m.Message.GroupThread = true }},
		"opted out":        {mutate: func(_ *fakeIntakeStore, m *Message, _ *fakeCreator) { m.Conversation.Consent = storage.ConsentOptedOut }},
		"short code":       {mutate: func(_ *fakeIntakeStore, m *Message, _ *fakeCreator) { m.Conversation.ContactAddress = "87654" }},
		"workspace number": {mutate: func(s *fakeIntakeStore, _ *Message, _ *fakeCreator) { s.own = true }},
		"workspace limit":  {mutate: func(s *fakeIntakeStore, _ *Message, _ *fakeCreator) { s.started = maxIntakeJobsPerHour }},
		"agent lacks grant": {mutate: func(_ *fakeIntakeStore, _ *Message, j *fakeCreator) {
			j.err = &service.CapabilityNotGrantedError{Name: "sms.reply"}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeIntakeStore{number: assignedNumber()}
			jobs := &fakeCreator{}
			m := intakeMessage()
			tc.mutate(store, &m, jobs)
			step, _ := newIntake(store, jobs)
			_, handled, err := step.Handle(context.Background(), m)
			if err != nil || handled {
				t.Errorf("handled=%v err=%v; the text must pass on to a person", handled, err)
			}
		})
	}
}

type fakeAck struct{ sent []string }

func (f *fakeAck) Acknowledge(_ context.Context, _ storage.Conversation, text string) error {
	f.sent = append(f.sent, text)
	return nil
}

type fakeChannel struct{ items []storage.AttentionItem }

func (f *fakeChannel) Notify(_ context.Context, item storage.AttentionItem) error {
	f.items = append(f.items, item)
	return nil
}

func TestNotifyRaisesAndAcknowledgesOnce(t *testing.T) {
	store := &fakeIntakeStore{itemCreated: true}
	ack, ch := &fakeAck{}, &fakeChannel{}
	step := &NotifyStep{Store: store, Channels: []AttentionChannel{ch}, Ack: ack, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	out, handled, err := step.Handle(context.Background(), intakeMessage())
	if err != nil || !handled || out.Disposition != DispositionNotified {
		t.Fatalf("out=%+v handled=%v err=%v", out, handled, err)
	}
	if len(store.raised) != 1 || !strings.Contains(store.raised[0].Summary, "leaking") {
		t.Errorf("raised = %+v", store.raised)
	}
	if len(ch.items) != 1 || len(ack.sent) != 1 || !strings.Contains(ack.sent[0], "Acme Plumbing") {
		t.Errorf("channels=%d acks=%v", len(ch.items), ack.sent)
	}

	// A later text folds into the open item: no second page, no second ack.
	store.itemCreated = false
	if _, _, err := step.Handle(context.Background(), intakeMessage()); err != nil {
		t.Fatal(err)
	}
	if len(ch.items) != 1 || len(ack.sent) != 1 {
		t.Errorf("a follow-up text paged again: channels=%d acks=%d", len(ch.items), len(ack.sent))
	}
}

func TestNotifyNeverAcknowledgesUnsafeThreads(t *testing.T) {
	for name, mutate := range map[string]func(*Message, *fakeIntakeStore){
		"group":     func(m *Message, _ *fakeIntakeStore) { m.Message.GroupThread = true },
		"opted out": func(m *Message, _ *fakeIntakeStore) { m.Conversation.Consent = storage.ConsentOptedOut },
		"workspace": func(_ *Message, s *fakeIntakeStore) { s.own = true },
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeIntakeStore{itemCreated: true}
			ack := &fakeAck{}
			m := intakeMessage()
			mutate(&m, store)
			step := &NotifyStep{Store: store, Ack: ack, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if _, _, err := step.Handle(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if len(ack.sent) != 0 {
				t.Errorf("acknowledged an unsafe thread: %v", ack.sent)
			}
		})
	}
}
