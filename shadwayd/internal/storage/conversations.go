package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Identity verification states. A claimed address is only the sender's word;
// a verified one was proven through a channel already on file.
const (
	IdentityClaimed  = "claimed"
	IdentityVerified = "verified"
)

// Conversation consent states, driven only by carrier keywords.
const (
	ConsentUnknown    = "unknown"
	ConsentOptedIn    = "opted_in"
	ConsentOptedOut   = "opted_out"
	ChannelSMS        = "sms"
	DirectionInbound  = "inbound"
	DirectionOutbound = "outbound"
)

// Inbound routing states.
const (
	RoutePending = "pending"
	RouteRouted  = "routed"
	RouteFailed  = "failed"
)

// Contact is a person or business the org exchanges messages with.
type Contact struct {
	ID, OrgID, Mode, DisplayName string
	CreatedAt                    time.Time
}

// ContactIdentity is one address a contact reaches the org from.
type ContactIdentity struct {
	ID, ContactID, Kind, Value, Status string
	VerifiedAt                         *time.Time
	FirstSeenAt                        time.Time
}

// Verified reports whether the address was proven, not merely claimed.
func (i ContactIdentity) Verified() bool { return i.Status == IdentityVerified }

// Conversation is one thread between a contact address and a workspace number.
type Conversation struct {
	ID, OrgID, Mode, ContactID, Channel string
	PhoneNumberID                       string
	WorkspaceAddress, ContactAddress    string
	Consent                             string
	LastMessageAt                       *time.Time
	CreatedAt                           time.Time
}

// ConversationMessage is one message in a thread.
type ConversationMessage struct {
	ID, ConversationID, Direction, ProviderMessageID string
	Body                                             string
	BodyWithheld                                     bool
	Media                                            json.RawMessage
	Keyword                                          string
	GroupThread                                      bool
	MandateID                                        string
	DeliveryStatus                                   string
	OccurredAt                                       time.Time
	RouteStatus, RouteDisposition                    string
	Attempts                                         int
	LeaseToken                                       string
}

// InboundRecord is a verified inbound message with canonical addresses.
type InboundRecord struct {
	ProviderMessageID string
	// WorkspaceAddress is the number the message reached; ContactAddress is
	// the sender. Both canonical E.164.
	WorkspaceAddress, ContactAddress string
	Body                             string
	Media                            json.RawMessage
	Parts                            int64
	Keyword                          string
	// GroupThread marks a group MMS, which nothing answers automatically.
	GroupThread bool
	OccurredAt  time.Time
	// RouteAt is when the router may first pick the message up. A short
	// delay lets a burst of texts reach the router as one batch.
	RouteAt time.Time
}

// InboundResult is what recording an inbound message produced.
type InboundResult struct {
	Conversation Conversation
	Identity     ContactIdentity
	Message      ConversationMessage
	// Duplicate means the vendor redelivered a message already recorded;
	// nothing was written.
	Duplicate bool
}

// RecordInbound commits one inbound message and queues it for routing. The
// tenant comes from the workspace number, never from the sender, because the
// sender address is forgeable. An unknown sender becomes a new contact with a
// claimed identity. A number the workspace does not own returns ErrNotFound.
func (s *Store) RecordInbound(ctx context.Context, rec InboundRecord) (InboundResult, error) {
	body, withheld := rec.Body, false
	if err := s.checkDurable(ctx, "conversation_message", []byte(body)); err != nil {
		body, withheld = "", true
	}
	media := rec.Media
	if len(media) == 0 {
		media = json.RawMessage("[]")
	}
	var out InboundResult
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		pn, err := q.GetPhoneNumberByE164(ctx, rec.WorkspaceAddress)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: resolve workspace number: %w", err)
		}
		identity, err := resolveIdentity(ctx, q, pn.OrgID, pn.Mode, "phone", rec.ContactAddress, rec.OccurredAt)
		if err != nil {
			return err
		}
		conv, err := q.UpsertConversation(ctx, sqlcgen.UpsertConversationParams{
			ID: ids.New("cnv"), OrgID: pn.OrgID, Mode: pn.Mode, ContactID: identity.ContactID,
			Channel: ChannelSMS, PhoneNumberID: pn.ID,
			WorkspaceAddress: rec.WorkspaceAddress, ContactAddress: rec.ContactAddress,
		})
		if err != nil {
			return fmt.Errorf("storage: upsert conversation: %w", err)
		}
		pending, routeAt := RoutePending, rec.RouteAt
		row, err := q.InsertConversationMessage(ctx, sqlcgen.InsertConversationMessageParams{
			ID: ids.New("cmsg"), OrgID: pn.OrgID, Mode: pn.Mode, ConversationID: conv.ID,
			Direction: DirectionInbound, ProviderMessageID: rec.ProviderMessageID,
			Body: body, BodyWithheld: withheld, Media: media, Parts: int32Ptr(rec.Parts),
			Keyword: rec.Keyword, GroupThread: rec.GroupThread, OccurredAt: rec.OccurredAt,
			RouteStatus: &pending, NextAttemptAt: &routeAt,
		})
		out.Conversation, out.Identity = toConversation(conv), identity
		if errors.Is(err, pgx.ErrNoRows) {
			out.Duplicate = true
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: insert inbound message: %w", err)
		}
		out.Message = toConversationMessage(row)
		if err := q.TouchConversation(ctx, sqlcgen.TouchConversationParams{ID: conv.ID, At: rec.OccurredAt}); err != nil {
			return fmt.Errorf("storage: touch conversation: %w", err)
		}
		return nil
	})
	return out, err
}

// resolveIdentity returns the identity for an address, creating a new contact
// with a claimed identity on first sight. A concurrent first sight of the
// same address loses the insert and reads the winner's row.
func resolveIdentity(ctx context.Context, q *sqlcgen.Queries, orgID, mode, kind, value string, seen time.Time) (ContactIdentity, error) {
	row, err := q.FindContactIdentity(ctx, sqlcgen.FindContactIdentityParams{OrgID: orgID, Mode: mode, Kind: kind, Value: value})
	if err == nil {
		return toContactIdentity(row), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ContactIdentity{}, fmt.Errorf("storage: find contact identity: %w", err)
	}
	contact, err := q.InsertContact(ctx, sqlcgen.InsertContactParams{ID: ids.New("ctc"), OrgID: orgID, Mode: mode})
	if err != nil {
		return ContactIdentity{}, fmt.Errorf("storage: insert contact: %w", err)
	}
	if _, err := q.InsertContactIdentity(ctx, sqlcgen.InsertContactIdentityParams{
		ID: ids.New("cid"), OrgID: orgID, Mode: mode, ContactID: contact.ID,
		Kind: kind, Value: value, FirstSeenAt: seen,
	}); err != nil {
		return ContactIdentity{}, fmt.Errorf("storage: insert contact identity: %w", err)
	}
	row, err = q.FindContactIdentity(ctx, sqlcgen.FindContactIdentityParams{OrgID: orgID, Mode: mode, Kind: kind, Value: value})
	if err != nil {
		return ContactIdentity{}, fmt.Errorf("storage: read contact identity: %w", err)
	}
	return toContactIdentity(row), nil
}

func toContactIdentity(r sqlcgen.ContactIdentity) ContactIdentity {
	return ContactIdentity{
		ID: r.ID, ContactID: r.ContactID, Kind: r.Kind, Value: r.Value, Status: r.Status,
		VerifiedAt: r.VerifiedAt, FirstSeenAt: r.FirstSeenAt,
	}
}

func toConversation(r sqlcgen.Conversation) Conversation {
	return Conversation{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, ContactID: r.ContactID, Channel: r.Channel,
		PhoneNumberID: r.PhoneNumberID, WorkspaceAddress: r.WorkspaceAddress,
		ContactAddress: r.ContactAddress, Consent: r.Consent, LastMessageAt: r.LastMessageAt,
		CreatedAt: r.CreatedAt,
	}
}

func toConversationMessage(r sqlcgen.ConversationMessage) ConversationMessage {
	return ConversationMessage{
		ID: r.ID, ConversationID: r.ConversationID, Direction: r.Direction,
		ProviderMessageID: r.ProviderMessageID, Body: r.Body, BodyWithheld: r.BodyWithheld,
		Media: r.Media, Keyword: r.Keyword, GroupThread: r.GroupThread, MandateID: derefStr(r.MandateID),
		DeliveryStatus: derefStr(r.DeliveryStatus), OccurredAt: r.OccurredAt,
		RouteStatus: derefStr(r.RouteStatus), RouteDisposition: derefStr(r.RouteDisposition),
		Attempts: int(r.Attempts), LeaseToken: derefStr(r.LeaseToken),
	}
}

func int32Ptr(n int64) *int32 {
	if n <= 0 {
		return nil
	}
	v := int32(n)
	return &v
}

// SetDeliveryStatus records a terminal delivery status for an outbound
// message. A status for a message we never recorded is ignored.
func (s *Store) SetDeliveryStatus(ctx context.Context, providerMessageID, status string) error {
	if _, err := s.q.SetDeliveryStatus(ctx, sqlcgen.SetDeliveryStatusParams{
		ProviderMessageID: providerMessageID, DeliveryStatus: &status,
	}); err != nil {
		return fmt.Errorf("storage: set delivery status: %w", err)
	}
	return nil
}

// InboundOutcome is the result of one routing attempt. Status RoutePending
// with NextAttemptAt schedules a retry; RouteRouted and RouteFailed are final.
type InboundOutcome struct {
	Status        string
	Disposition   string
	MandateID     string
	LastError     string
	NextAttemptAt *time.Time
}

// ConversationJob is a job linked to a conversation, with its current status.
type ConversationJob struct {
	MandateID, Role, Status, AgentID string
	LastActiveAt                     time.Time
}

// ClaimInboundMessage leases the next routable inbound message. ErrNotFound
// means nothing is due.
func (s *Store) ClaimInboundMessage(ctx context.Context, token string, now, leaseUntil time.Time) (ConversationMessage, error) {
	row, err := s.q.ClaimInboundMessage(ctx, sqlcgen.ClaimInboundMessageParams{
		Now: now, LeaseToken: token, LeaseUntil: leaseUntil,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ConversationMessage{}, ErrNotFound
	}
	if err != nil {
		return ConversationMessage{}, fmt.Errorf("storage: claim inbound message: %w", err)
	}
	return toConversationMessage(row), nil
}

// SettleInboundMessage records a routing outcome under the lease token. A
// lost lease (another attempt took over) settles nothing and is not an error:
// the newer attempt owns the outcome.
func (s *Store) SettleInboundMessage(ctx context.Context, id, token string, out InboundOutcome, now time.Time) error {
	if _, err := s.q.SettleInboundMessage(ctx, sqlcgen.SettleInboundMessageParams{
		RouteStatus: out.Status, RouteDisposition: strPtr(out.Disposition), MandateID: strPtr(out.MandateID),
		LastError: strPtr(out.LastError), Now: now, NextAttemptAt: out.NextAttemptAt,
		ID: id, LeaseToken: token,
	}); err != nil {
		return fmt.Errorf("storage: settle inbound message %s: %w", id, err)
	}
	return nil
}

// GetConversationByID reads a conversation the caller already holds the id of.
func (s *Store) GetConversationByID(ctx context.Context, id string) (Conversation, error) {
	row, err := s.q.GetConversationByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Conversation{}, ErrNotFound
	}
	if err != nil {
		return Conversation{}, fmt.Errorf("storage: get conversation %s: %w", id, err)
	}
	return toConversation(row), nil
}

// ConversationIdentity returns the identity behind a conversation's contact
// address, which carries whether the sender is verified.
func (s *Store) ConversationIdentity(ctx context.Context, c Conversation) (ContactIdentity, error) {
	row, err := s.q.FindContactIdentity(ctx, sqlcgen.FindContactIdentityParams{
		OrgID: c.OrgID, Mode: c.Mode, Kind: "phone", Value: c.ContactAddress,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ContactIdentity{}, ErrNotFound
	}
	if err != nil {
		return ContactIdentity{}, fmt.Errorf("storage: conversation identity: %w", err)
	}
	return toContactIdentity(row), nil
}

// ListConversationJobs returns the jobs linked to a conversation, most
// recently active first.
func (s *Store) ListConversationJobs(ctx context.Context, conversationID string) ([]ConversationJob, error) {
	rows, err := s.q.ListConversationJobs(ctx, conversationID)
	if err != nil {
		return nil, fmt.Errorf("storage: list conversation jobs: %w", err)
	}
	out := make([]ConversationJob, 0, len(rows))
	for _, r := range rows {
		out = append(out, ConversationJob{
			MandateID: r.MandateID, Role: r.Role, Status: r.Status, AgentID: r.AgentID, LastActiveAt: r.LastActiveAt,
		})
	}
	return out, nil
}

// LinkConversationJob records that a job took part in a conversation at at.
func (s *Store) LinkConversationJob(ctx context.Context, c Conversation, mandateID, role string, at time.Time) error {
	if err := s.q.LinkConversationJob(ctx, sqlcgen.LinkConversationJobParams{
		ConversationID: c.ID, MandateID: mandateID, OrgID: c.OrgID, Mode: c.Mode, Role: role, At: at,
	}); err != nil {
		return fmt.Errorf("storage: link conversation job: %w", err)
	}
	return nil
}

// SetConversationConsent applies a carrier consent keyword received at at. A
// keyword older than the last recorded change is ignored.
func (s *Store) SetConversationConsent(ctx context.Context, id, consent string, at time.Time) error {
	if _, err := s.q.SetConversationConsent(ctx, sqlcgen.SetConversationConsentParams{
		Consent: consent, At: at, ID: id,
	}); err != nil {
		return fmt.Errorf("storage: set conversation consent: %w", err)
	}
	return nil
}

// OutboundOpen names the thread an outbound send is about to use.
type OutboundOpen struct {
	OrgID, Mode, MandateID string
	// WorkspaceAddress is the sending number; ContactAddress the canonical
	// destination.
	WorkspaceAddress, ContactAddress string
	At                               time.Time
}

// OpenOutboundConversation returns the thread a job is about to text on, and
// links the job to it, before the send is dispatched. Opening first lets the
// caller refuse an opted-out thread without calling the vendor, and means a
// reply that races the send's receipt still finds the job. A sending number
// outside the tenant returns ErrNotFound.
func (s *Store) OpenOutboundConversation(ctx context.Context, o OutboundOpen) (Conversation, error) {
	var out Conversation
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		pn, err := q.GetPhoneNumberForSender(ctx, sqlcgen.GetPhoneNumberForSenderParams{
			E164: o.WorkspaceAddress, OrgID: o.OrgID, Mode: o.Mode,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: resolve sending number: %w", err)
		}
		identity, err := resolveIdentity(ctx, q, o.OrgID, o.Mode, "phone", o.ContactAddress, o.At)
		if err != nil {
			return err
		}
		row, err := q.UpsertConversation(ctx, sqlcgen.UpsertConversationParams{
			ID: ids.New("cnv"), OrgID: o.OrgID, Mode: o.Mode, ContactID: identity.ContactID,
			Channel: ChannelSMS, PhoneNumberID: pn.ID,
			WorkspaceAddress: o.WorkspaceAddress, ContactAddress: o.ContactAddress,
		})
		if err != nil {
			return fmt.Errorf("storage: upsert conversation: %w", err)
		}
		if err := q.LinkConversationJob(ctx, sqlcgen.LinkConversationJobParams{
			ConversationID: row.ID, MandateID: o.MandateID, OrgID: o.OrgID, Mode: o.Mode,
			Role: "participant", At: o.At,
		}); err != nil {
			return fmt.Errorf("storage: link conversation job: %w", err)
		}
		out = toConversation(row)
		return nil
	})
	return out, err
}

// OutboundMessage is one message a job sent on a conversation.
type OutboundMessage struct {
	Conversation      Conversation
	MandateID         string
	ProviderMessageID string
	Body              string
	Parts             int64
	Status            string
	OccurredAt        time.Time
}

// RecordOutboundMessage appends a sent message to its thread. Recording the
// same vendor message twice is a no-op.
func (s *Store) RecordOutboundMessage(ctx context.Context, m OutboundMessage) error {
	body, withheld := m.Body, false
	if err := s.checkDurable(ctx, "conversation_message", []byte(body)); err != nil {
		body, withheld = "", true
	}
	c := m.Conversation
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.InsertConversationMessage(ctx, sqlcgen.InsertConversationMessageParams{
			ID: ids.New("cmsg"), OrgID: c.OrgID, Mode: c.Mode, ConversationID: c.ID,
			Direction: DirectionOutbound, ProviderMessageID: m.ProviderMessageID,
			Body: body, BodyWithheld: withheld, Media: []byte("[]"), Parts: int32Ptr(m.Parts),
			MandateID: strPtr(m.MandateID), DeliveryStatus: strPtr(m.Status), OccurredAt: m.OccurredAt,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: insert outbound message: %w", err)
		}
		if err := q.TouchConversation(ctx, sqlcgen.TouchConversationParams{ID: c.ID, At: m.OccurredAt}); err != nil {
			return fmt.Errorf("storage: touch conversation: %w", err)
		}
		return nil
	})
}

// GetConversation reads a conversation within a tenant scope.
func (s *Store) GetConversation(ctx context.Context, id, orgID, mode string) (Conversation, error) {
	row, err := s.q.GetConversation(ctx, sqlcgen.GetConversationParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Conversation{}, ErrNotFound
	}
	if err != nil {
		return Conversation{}, fmt.Errorf("storage: get conversation %s: %w", id, err)
	}
	return toConversation(row), nil
}

// ListConversationMessages returns the newest limit messages of a thread,
// oldest first.
func (s *Store) ListConversationMessages(ctx context.Context, conversationID string, limit int32) ([]ConversationMessage, error) {
	rows, err := s.q.ListConversationMessages(ctx, sqlcgen.ListConversationMessagesParams{
		ConversationID: conversationID, Lim: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list conversation messages: %w", err)
	}
	// Rows arrive newest first; this read returns reading order.
	out := make([]ConversationMessage, len(rows))
	for i, r := range rows {
		out[len(rows)-1-i] = toConversationMessage(r)
	}
	return out, nil
}

// ContactJob is a running job linked to a contact.
type ContactJob struct {
	MandateID, Objective, Status string
	LastActiveAt                 time.Time
}

// ListContactOpenJobs returns running jobs linked to any of a contact's
// conversations.
func (s *Store) ListContactOpenJobs(ctx context.Context, contactID, orgID, mode string) ([]ContactJob, error) {
	rows, err := s.q.ListContactOpenJobs(ctx, sqlcgen.ListContactOpenJobsParams{ContactID: contactID, OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list contact jobs: %w", err)
	}
	out := make([]ContactJob, 0, len(rows))
	for _, r := range rows {
		out = append(out, ContactJob{MandateID: r.ID, Objective: r.Objective, Status: r.Status, LastActiveAt: r.LastActiveAt})
	}
	return out, nil
}

// CountIntakeRepliesSince counts texts intake jobs sent on a conversation
// since a cutoff.
func (s *Store) CountIntakeRepliesSince(ctx context.Context, conversationID string, since time.Time) (int, error) {
	n, err := s.q.CountIntakeRepliesSince(ctx, sqlcgen.CountIntakeRepliesSinceParams{ConversationID: conversationID, OccurredAt: since})
	if err != nil {
		return 0, fmt.Errorf("storage: count intake replies: %w", err)
	}
	return int(n), nil
}

// CountIntakeJobsSince counts intake jobs a tenant started since a cutoff.
func (s *Store) CountIntakeJobsSince(ctx context.Context, orgID, mode string, since time.Time) (int, error) {
	n, err := s.q.CountIntakeJobsSince(ctx, sqlcgen.CountIntakeJobsSinceParams{OrgID: orgID, Mode: mode, LinkedAt: since})
	if err != nil {
		return 0, fmt.Errorf("storage: count intake jobs: %w", err)
	}
	return int(n), nil
}

// HasConversationHandoff reports whether, since a cutoff, the conversation
// was handed to a job other than mandateID or raised to a person.
func (s *Store) HasConversationHandoff(ctx context.Context, conversationID, mandateID string, since time.Time) (bool, error) {
	ok, err := s.q.HasConversationHandoff(ctx, sqlcgen.HasConversationHandoffParams{
		ConversationID: conversationID, MandateID: mandateID, Since: since,
	})
	if err != nil {
		return false, fmt.Errorf("storage: check conversation handoff: %w", err)
	}
	return ok, nil
}

// FindMandateByOrigin returns the job the runtime opened for an origin, or
// ErrNotFound.
func (s *Store) FindMandateByOrigin(ctx context.Context, orgID, mode, origin string) (string, error) {
	id, err := s.q.FindMandateByOrigin(ctx, sqlcgen.FindMandateByOriginParams{
		OrgID: orgID, Mode: mode, Origin: origin,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: find job by origin: %w", err)
	}
	return id, nil
}

// IsWorkspaceNumber reports whether an address is any workspace's own number.
func (s *Store) IsWorkspaceNumber(ctx context.Context, e164 string) (bool, error) {
	ok, err := s.q.IsWorkspaceNumber(ctx, e164)
	if err != nil {
		return false, fmt.Errorf("storage: check workspace number: %w", err)
	}
	return ok, nil
}

// MissingProviderMessageIDs returns the vendor ids from ids that no
// conversation message holds.
func (s *Store) MissingProviderMessageIDs(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	missing, err := s.q.MissingProviderMessageIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("storage: find missing messages: %w", err)
	}
	return missing, nil
}
