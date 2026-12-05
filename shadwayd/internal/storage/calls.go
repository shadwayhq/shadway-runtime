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

// Recording consent on a call: the person's answer to "may I record this?".
const (
	RecordConsentUnknown  = "unknown"
	RecordConsentAgreed   = "agreed"
	RecordConsentDeclined = "declined"
	RecordConsentOff      = "off"
)

// Recording states of a call. A recording is pending from the call's end until
// the copy into the object store lands; declined and withheld calls never had
// one kept; deleted ones aged out.
const (
	RecordingNone     = "none"
	RecordingPending  = "pending"
	RecordingStored   = "stored"
	RecordingDeclined = "declined"
	RecordingWithheld = "withheld"
	RecordingDeleted  = "deleted"
	RecordingFailed   = "failed"
)

// Transcript item kinds a person reads.
const (
	CallItemSpeech  = "speech"
	CallItemAgreed  = "agreed"
	CallItemConsent = "consent"
	CallItemAction  = "action"
)

// Call is the record of one call as people read it.
type Call struct {
	ID              string
	OperationID     string
	RootOperationID string
	OrgID           string
	Mode            string
	MandateID       string
	TaskID          string
	AgentID         string
	ContactID       string
	PhoneNumberID   string
	Direction       string
	Status          string
	ErrorCode       string
	ProviderCallID  string
	From            string
	To              string
	AttemptedAt     time.Time
	StartedAt       *time.Time
	EndedAt         *time.Time
	DurationMs      *int64
	EndReason       string
	Summary         string
	Voicemail       bool
	Consent         string
	ConsentAtMs     *int32
	RecordingStatus string
	RecordingKey    string
	RecordingBytes  *int64
	RecordingSource string
	// RecordingAttempts counts copy attempts, including one in flight.
	RecordingAttempts int
	TakenOverBy       string
	TakenOverAt       *time.Time
	EndedBy           string
	RetainUntil       *time.Time
	Sensitive         bool
	UpdatedAt         time.Time
}

// Live reports whether the call is still connected or connecting.
func (c Call) Live() bool {
	return c.Status == CallRegistered || c.Status == CallOngoing
}

// Counterpart is the number on the other end of the call.
func (c Call) Counterpart() string {
	if c.Direction == "inbound" {
		return c.From
	}
	return c.To
}

// CallItem is one entry of a call's transcript as people read it. Times are
// milliseconds from the start of the call.
type CallItem struct {
	Kind    string `json:"kind"`
	Speaker string `json:"speaker,omitempty"`
	Text    string `json:"text,omitempty"`
	StartMs int64  `json:"start_ms"`
	EndMs   int64  `json:"end_ms,omitempty"`
	Action  string `json:"action,omitempty"`
	Status  string `json:"status,omitempty"`
	Agreed  *bool  `json:"agreed,omitempty"`
	// Withheld marks a turn whose words held a protected value and were not
	// kept.
	Withheld bool `json:"withheld,omitempty"`
}

// CallTranscript is a call's whole transcript; Version increases with every
// change so a live reader can tell a new document from a redelivered one.
type CallTranscript struct {
	Items     []CallItem
	Version   int
	UpdatedAt time.Time
}

// CallNote is what a person told Shadway during a call.
type CallNote struct {
	ID          string
	CallID      string
	AuthorActor string
	Body        string
	AtMs        *int32
	CreatedAt   time.Time
	DeliveredAt *time.Time
}

// CallObservation is what one call webhook says about a call. Zero fields say
// nothing: the merge keeps what the record already holds.
type CallObservation struct {
	ProviderCallID string
	// OperationID finds an outbound call whose create response has not landed.
	OperationID string
	Status      string
	StartedAt   *time.Time
	EndedAt     *time.Time
	DurationMs  *int64
	EndReason   string
	Summary     string
	Voicemail   bool
	// Ended says the call is over: retention starts and the recording is
	// queued or dropped.
	Ended        bool
	RecordingURL string
	// Transcript, when non-nil, replaces the stored transcript.
	Transcript []CallItem
	// Consent, when set, records the person's answer to the recording question
	// and ConsentAtMs where in the call they gave it.
	Consent     string
	ConsentAtMs *int32
}

// ObserveCall folds one webhook's observation into the call record under a row
// lock and wakes the call's live readers when anything changed. First
// timestamps win, later outcomes fill in, status only advances, and a stale
// transcript never replaces a newer one, so a redelivered or out-of-order
// webhook is harmless. A call this deployment did
// not place or answer returns ErrNotFound.
func (s *Store) ObserveCall(ctx context.Context, obs CallObservation, now time.Time) (Call, error) {
	var out sqlcgen.PhoneCall
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := q.GetPhoneCallForObserve(ctx, sqlcgen.GetPhoneCallForObserveParams{
			ProviderCallID: obs.ProviderCallID, OperationID: obs.OperationID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock call %s: %w", obs.ProviderCallID, err)
		}
		settings, err := phoneSettings(ctx, q, cur.OrgID, cur.Mode)
		if err != nil {
			return err
		}
		next, err := s.mergeCall(ctx, q, cur, obs, settings, now)
		if err != nil {
			return err
		}
		out, err = q.UpdateCallRecord(ctx, next)
		if err != nil {
			return fmt.Errorf("storage: update call %s: %w", cur.ID, err)
		}
		if obs.Transcript != nil && keepsTranscript(out) {
			stale, err := staleTranscript(ctx, q, cur, obs)
			if err != nil {
				return err
			}
			if !stale {
				if err := s.putTranscript(ctx, q, out.OperationID, obs.Transcript); err != nil {
					return err
				}
			}
		}
		if out.EndedAt != nil && !keepsTranscript(out) {
			if err := q.DeleteCallTranscript(ctx, out.OperationID); err != nil {
				return fmt.Errorf("storage: drop transcript %s: %w", out.ID, err)
			}
		}
		// A wake is cheap and only a hint; sending one per webhook is simpler and
		// safer than proving nothing changed.
		return notifyCall(ctx, q, out)
	})
	if err != nil {
		return Call{}, err
	}
	return callFromRow(out), nil
}

// mergeCall computes the record after an observation.
func (s *Store) mergeCall(ctx context.Context, q *sqlcgen.Queries, cur sqlcgen.PhoneCall, obs CallObservation, settings PhoneSettings, now time.Time) (sqlcgen.UpdateCallRecordParams, error) {
	p := sqlcgen.UpdateCallRecordParams{
		OperationID: cur.OperationID, ProviderCallID: cur.ProviderCallID, Status: cur.Status,
		MandateID: cur.MandateID, ContactID: cur.ContactID,
		StartedAt: cur.StartedAt, EndedAt: cur.EndedAt, DurationMs: cur.DurationMs,
		EndReason: cur.EndReason, Summary: cur.Summary, Voicemail: cur.Voicemail || obs.Voicemail,
		Consent: cur.Consent, ConsentAtMs: cur.ConsentAtMs,
		RecordingStatus: cur.RecordingStatus, RecordingSource: cur.RecordingSource,
		RecordingNextAt: cur.RecordingNextAt, RetainUntil: cur.RetainUntil,
	}
	if p.ProviderCallID == "" {
		p.ProviderCallID = obs.ProviderCallID
	}
	if obs.Status != "" && phoneCallRank(obs.Status) > phoneCallRank(p.Status) {
		p.Status = obs.Status
	}
	if p.StartedAt == nil {
		p.StartedAt = obs.StartedAt
	}
	if obs.EndedAt != nil {
		p.EndedAt = obs.EndedAt
	}
	if obs.DurationMs != nil {
		p.DurationMs = obs.DurationMs
	}
	if obs.EndReason != "" {
		p.EndReason = obs.EndReason
	}
	if obs.Summary != "" {
		p.Summary = obs.Summary
	}
	if !settings.RecordCalls {
		p.Consent = RecordConsentOff
	} else if obs.Consent != "" && p.Consent == RecordConsentUnknown {
		p.Consent, p.ConsentAtMs = obs.Consent, obs.ConsentAtMs
	}
	if p.ContactID == nil {
		if other := counterpart(cur); other != "" {
			identity, err := resolveIdentity(ctx, q, cur.OrgID, cur.Mode, "phone", other, now)
			if err != nil {
				return p, err
			}
			p.ContactID = &identity.ContactID
		}
	}
	if obs.Ended && p.EndedAt == nil {
		ended := now
		p.EndedAt = &ended
	}
	if p.EndedAt != nil && p.RetainUntil == nil {
		until := p.EndedAt.AddDate(0, 0, settings.RetentionDays)
		p.RetainUntil = &until
	}
	if p.EndedAt != nil && p.RecordingStatus == RecordingNone {
		source := obs.RecordingURL
		if source == "" {
			source = p.RecordingSource
		}
		switch {
		case cur.Sensitive:
			p.RecordingStatus = RecordingWithheld
		case p.Consent == RecordConsentDeclined || p.Consent == RecordConsentOff:
			p.RecordingStatus, p.RecordingSource = RecordingDeclined, ""
		case p.Consent != RecordConsentAgreed:
			// No answer yet (a voicemail, a hangup, a consent report still in
			// flight): copy nothing, but remember where the recording is, so
			// agreement that lands with a later webhook can still queue it.
			p.RecordingSource = source
		case source != "":
			p.RecordingStatus, p.RecordingSource = RecordingPending, source
			due := now
			p.RecordingNextAt = &due
		}
	}
	return p, nil
}

// keepsTranscript reports whether a call's words may be kept: not when it
// carried a protected value, and once it ended, only with the person's
// agreement to record. Silence is not agreement, so a call that ended before
// the question was answered keeps nothing.
func keepsTranscript(row sqlcgen.PhoneCall) bool {
	if row.Sensitive {
		return false
	}
	return row.EndedAt == nil || row.Consent == RecordConsentAgreed
}

// staleTranscript reports whether a live transcript update is older than what
// the record holds. Retell sends webhooks without waiting on each other and
// retries failures, so arrival order is not conversation order. The transcript
// that comes with the call's end is the vendor's settled account and always
// wins, even when it merged turns; a live update loses to it once the call has
// ended, and loses to a live update that already holds more turns. The row
// lock ObserveCall holds serializes this check with the write.
func staleTranscript(ctx context.Context, q *sqlcgen.Queries, cur sqlcgen.PhoneCall, obs CallObservation) (bool, error) {
	if obs.Ended {
		return false, nil
	}
	if cur.EndedAt != nil {
		return true, nil
	}
	// Counted in SQL: a long call sends one update per turn, and decoding the
	// whole document each time would grow with the call.
	stored, err := q.CountCallTranscriptItems(ctx, cur.OperationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: count transcript %s: %w", cur.OperationID, err)
	}
	return len(obs.Transcript) < int(stored), nil
}

// putTranscript replaces the transcript document. A turn whose words trip the
// durable guard (a card number read aloud, a value Shadway was given to speak)
// is kept as a withheld marker rather than refusing the whole transcript.
func (s *Store) putTranscript(ctx context.Context, q *sqlcgen.Queries, operationID string, items []CallItem) error {
	clean := make([]CallItem, len(items))
	for i, item := range items {
		if item.Text != "" {
			if err := s.checkDurable(ctx, "call_transcript", []byte(item.Text)); err != nil {
				item.Text, item.Withheld = "", true
			}
		}
		clean[i] = item
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return fmt.Errorf("storage: encode transcript: %w", err)
	}
	if _, err := q.PutCallTranscript(ctx, sqlcgen.PutCallTranscriptParams{OperationID: operationID, Items: raw}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("storage: put transcript %s: %w", operationID, err)
	}
	return nil
}

// MarkCallSensitive records that a call carried a protected value and drops
// whatever transcript was kept so far: from here its words are not stored.
func (s *Store) MarkCallSensitive(ctx context.Context, operationID string) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.MarkCallSensitive(ctx, operationID); err != nil {
			return fmt.Errorf("storage: mark call %s sensitive: %w", operationID, err)
		}
		if err := q.DeleteCallTranscript(ctx, operationID); err != nil {
			return fmt.Errorf("storage: drop transcript %s: %w", operationID, err)
		}
		row, err := q.GetPhoneCall(ctx, operationID)
		if err != nil {
			return fmt.Errorf("storage: read call %s: %w", operationID, err)
		}
		return notifyCall(ctx, q, row)
	})
}

// InboundCall is an answered inbound call, recorded at the answer decision.
type InboundCall struct {
	ProviderCallID string
	OrgID          string
	Mode           string
	AgentID        string
	PhoneNumberID  string
	From           string
	To             string
	MandateID      string
	At             time.Time
}

// RecordInboundCall creates the record of an inbound call, idempotently on the
// vendor's preallocated call id, and links the caller to a contact.
func (s *Store) RecordInboundCall(ctx context.Context, in InboundCall) (Call, error) {
	var out sqlcgen.PhoneCall
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		settings, err := phoneSettings(ctx, q, in.OrgID, in.Mode)
		if err != nil {
			return err
		}
		consent := RecordConsentUnknown
		if !settings.RecordCalls {
			consent = RecordConsentOff
		}
		var contactID *string
		if in.From != "" {
			identity, err := resolveIdentity(ctx, q, in.OrgID, in.Mode, "phone", in.From, in.At)
			if err != nil {
				return err
			}
			contactID = &identity.ContactID
		}
		out, err = q.InsertInboundCall(ctx, sqlcgen.InsertInboundCallParams{
			ProviderCallID: in.ProviderCallID, OrgID: in.OrgID, Mode: in.Mode,
			AgentID: strPtrOrNil(in.AgentID), PhoneNumberID: strPtrOrNil(in.PhoneNumberID),
			FromNumber: in.From, ToNumber: in.To, MandateID: strPtrOrNil(in.MandateID),
			ContactID: contactID, Consent: consent,
		})
		if err != nil {
			return fmt.Errorf("storage: record inbound call %s: %w", in.ProviderCallID, err)
		}
		return nil
	})
	if err != nil {
		return Call{}, err
	}
	return callFromRow(out), nil
}

// GetCall reads one call by its public id within a workspace.
func (s *Store) GetCall(ctx context.Context, orgID, mode, id string) (Call, error) {
	row, err := s.q.GetCallByID(ctx, sqlcgen.GetCallByIDParams{OrgID: orgID, Mode: mode, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return Call{}, ErrNotFound
	}
	if err != nil {
		return Call{}, fmt.Errorf("storage: get call %s: %w", id, err)
	}
	return callFromRow(row), nil
}

// GetCallByProviderID reads a call by the vendor's call id.
func (s *Store) GetCallByProviderID(ctx context.Context, providerCallID string) (Call, error) {
	row, err := s.q.GetPhoneCallByProviderID(ctx, providerCallID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Call{}, ErrNotFound
	}
	if err != nil {
		return Call{}, fmt.Errorf("storage: get call by provider id %s: %w", providerCallID, err)
	}
	return callFromRow(row), nil
}

// CallFilter narrows a call list. Empty fields do not filter.
type CallFilter struct {
	MandateID     string
	ContactID     string
	PhoneNumberID string
	// BeforeAt and BeforeID are the keyset cursor: the last call of the
	// previous page.
	BeforeAt *time.Time
	BeforeID string
}

// ListCalls pages a workspace's calls newest first. It reads limit+1 rows so
// the caller can tell whether another page follows.
func (s *Store) ListCalls(ctx context.Context, orgID, mode string, f CallFilter, limit int) ([]Call, error) {
	rows, err := s.q.ListCalls(ctx, sqlcgen.ListCallsParams{
		OrgID: orgID, Mode: mode,
		MandateID: strPtrOrNil(f.MandateID), ContactID: strPtrOrNil(f.ContactID), PhoneNumberID: strPtrOrNil(f.PhoneNumberID),
		BeforeAt: f.BeforeAt, BeforeID: f.BeforeID, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list calls: %w", err)
	}
	calls := make([]Call, len(rows))
	for i, row := range rows {
		calls[i] = callFromRow(row)
	}
	return calls, nil
}

// GetCallTranscript reads a call's transcript. A call with none (not started,
// or its words were not kept) returns an empty transcript, not an error.
func (s *Store) GetCallTranscript(ctx context.Context, operationID string) (CallTranscript, error) {
	row, err := s.q.GetCallTranscript(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return CallTranscript{}, nil
	}
	if err != nil {
		return CallTranscript{}, fmt.Errorf("storage: get transcript %s: %w", operationID, err)
	}
	var items []CallItem
	if err := json.Unmarshal(row.Items, &items); err != nil {
		return CallTranscript{}, fmt.Errorf("storage: decode transcript %s: %w", operationID, err)
	}
	return CallTranscript{Items: items, Version: int(row.Version), UpdatedAt: row.UpdatedAt}, nil
}

// AddCallNote stores a person's note to Shadway on a call and wakes the call's
// live readers.
func (s *Store) AddCallNote(ctx context.Context, call Call, authorActorID, body string, atMs *int32) (CallNote, error) {
	if err := s.checkDurable(ctx, "call_note", []byte(body)); err != nil {
		return CallNote{}, err
	}
	var out sqlcgen.PhoneCallNote
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		var err error
		out, err = q.InsertCallNote(ctx, sqlcgen.InsertCallNoteParams{
			ID: ids.New("cnote"), OperationID: call.OperationID, OrgID: call.OrgID, Mode: call.Mode,
			AuthorActorID: authorActorID, Body: body, AtMs: atMs,
		})
		if err != nil {
			return fmt.Errorf("storage: add note to call %s: %w", call.ID, err)
		}
		return q.NotifyCallChanged(ctx, callPayload(call.OrgID, call.Mode, call.ID))
	})
	if err != nil {
		return CallNote{}, err
	}
	return callNoteFromRow(out, call.ID), nil
}

// MarkCallNoteDelivered stamps a note once the live call received it.
func (s *Store) MarkCallNoteDelivered(ctx context.Context, noteID string) error {
	if err := s.q.MarkCallNoteDelivered(ctx, noteID); err != nil {
		return fmt.Errorf("storage: mark note %s delivered: %w", noteID, err)
	}
	return nil
}

// ListCallNotes reads a call's notes in the order they were sent.
func (s *Store) ListCallNotes(ctx context.Context, call Call) ([]CallNote, error) {
	rows, err := s.q.ListCallNotes(ctx, call.OperationID)
	if err != nil {
		return nil, fmt.Errorf("storage: list notes of call %s: %w", call.ID, err)
	}
	notes := make([]CallNote, len(rows))
	for i, row := range rows {
		notes[i] = callNoteFromRow(row, call.ID)
	}
	return notes, nil
}

// SetCallTakenOver stamps the person who took a call over. It reports false
// when someone already had.
func (s *Store) SetCallTakenOver(ctx context.Context, call Call, actorID string) (bool, error) {
	var taken bool
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.SetCallTakenOver(ctx, sqlcgen.SetCallTakenOverParams{OperationID: call.OperationID, TakenOverBy: &actorID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: take over call %s: %w", call.ID, err)
		}
		taken = true
		return q.NotifyCallChanged(ctx, callPayload(call.OrgID, call.Mode, call.ID))
	})
	return taken, err
}

// SetCallEndedBy stamps the person who ended a call, once.
func (s *Store) SetCallEndedBy(ctx context.Context, call Call, actorID string) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.SetCallEndedBy(ctx, sqlcgen.SetCallEndedByParams{OperationID: call.OperationID, EndedBy: &actorID}); err != nil {
			return fmt.Errorf("storage: stamp call %s ended: %w", call.ID, err)
		}
		return q.NotifyCallChanged(ctx, callPayload(call.OrgID, call.Mode, call.ID))
	})
}

// ClaimDueRecordings leases up to batch recordings waiting to be copied until
// leaseUntil.
func (s *Store) ClaimDueRecordings(ctx context.Context, now, leaseUntil time.Time, batch int) ([]Call, error) {
	rows, err := s.q.ClaimDueRecordings(ctx, sqlcgen.ClaimDueRecordingsParams{
		LeaseUntil: &leaseUntil, Now: &now, Batch: int32(batch),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: claim due recordings: %w", err)
	}
	calls := make([]Call, len(rows))
	for i, row := range rows {
		calls[i] = callFromRow(row)
	}
	return calls, nil
}

// ClaimDueVendorDeletes leases settled calls whose copy at the vendor must be
// deleted: ended before endedBefore without agreement to record, or carrying a
// protected value. The lease lasts until leaseUntil, so a failed delete retries
// then.
func (s *Store) ClaimDueVendorDeletes(ctx context.Context, now, endedBefore, leaseUntil time.Time, batch int) ([]Call, error) {
	rows, err := s.q.ClaimDueVendorDeletes(ctx, sqlcgen.ClaimDueVendorDeletesParams{
		LeaseUntil: &leaseUntil, EndedBefore: &endedBefore, Now: &now, Batch: int32(batch),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: claim vendor deletes: %w", err)
	}
	calls := make([]Call, len(rows))
	for i, row := range rows {
		calls[i] = callFromRow(row)
	}
	return calls, nil
}

// SetVendorDeleted records that the vendor's copy of a call is gone.
func (s *Store) SetVendorDeleted(ctx context.Context, call Call, at time.Time) error {
	if err := s.q.SetVendorDeleted(ctx, sqlcgen.SetVendorDeletedParams{OperationID: call.OperationID, DeletedAt: &at}); err != nil {
		return fmt.Errorf("storage: mark vendor copy deleted %s: %w", call.ID, err)
	}
	return nil
}

// SetRecordingStored points a call at its copied recording and wakes its
// readers.
func (s *Store) SetRecordingStored(ctx context.Context, call Call, key string, size int64) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.SetRecordingStored(ctx, sqlcgen.SetRecordingStoredParams{
			OperationID: call.OperationID, RecordingKey: key, RecordingBytes: &size,
		}); err != nil {
			return fmt.Errorf("storage: store recording of %s: %w", call.ID, err)
		}
		return q.NotifyCallChanged(ctx, callPayload(call.OrgID, call.Mode, call.ID))
	})
}

// SetRecordingRetry schedules another copy attempt.
func (s *Store) SetRecordingRetry(ctx context.Context, call Call, at time.Time) error {
	if err := s.q.SetRecordingRetry(ctx, sqlcgen.SetRecordingRetryParams{OperationID: call.OperationID, RecordingNextAt: &at}); err != nil {
		return fmt.Errorf("storage: retry recording of %s: %w", call.ID, err)
	}
	return nil
}

// SetRecordingFailed gives up on copying a recording.
func (s *Store) SetRecordingFailed(ctx context.Context, call Call) error {
	if err := s.q.SetRecordingFailed(ctx, call.OperationID); err != nil {
		return fmt.Errorf("storage: fail recording of %s: %w", call.ID, err)
	}
	return nil
}

// ListExpiredCallContent finds calls whose recording and transcript are past
// retention.
func (s *Store) ListExpiredCallContent(ctx context.Context, now time.Time, batch int) ([]Call, error) {
	rows, err := s.q.ListExpiredCallContent(ctx, sqlcgen.ListExpiredCallContentParams{Now: &now, Batch: int32(batch)})
	if err != nil {
		return nil, fmt.Errorf("storage: list expired calls: %w", err)
	}
	calls := make([]Call, len(rows))
	for i, row := range rows {
		calls[i] = callFromRow(row)
	}
	return calls, nil
}

// ForgetCallContent deletes a call's transcript and notes and marks its
// recording deleted. The caller deletes the recording object first, so a
// failure between the two leaves an orphan row pointing at nothing rather than
// an object nothing points at.
func (s *Store) ForgetCallContent(ctx context.Context, call Call) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.DeleteCallTranscript(ctx, call.OperationID); err != nil {
			return fmt.Errorf("storage: delete transcript of %s: %w", call.ID, err)
		}
		if err := q.DeleteCallNotes(ctx, call.OperationID); err != nil {
			return fmt.Errorf("storage: delete notes of %s: %w", call.ID, err)
		}
		if err := q.ForgetCallContent(ctx, call.OperationID); err != nil {
			return fmt.Errorf("storage: forget call %s: %w", call.ID, err)
		}
		return nil
	})
}

func notifyCall(ctx context.Context, q *sqlcgen.Queries, row sqlcgen.PhoneCall) error {
	if err := q.NotifyCallChanged(ctx, callPayload(row.OrgID, row.Mode, row.ID)); err != nil {
		return fmt.Errorf("storage: notify call %s: %w", row.ID, err)
	}
	return nil
}

func callPayload(orgID, mode, id string) string { return orgID + "|" + mode + "|" + id }

func counterpart(row sqlcgen.PhoneCall) string {
	if row.Direction == "inbound" {
		return row.FromNumber
	}
	return row.ToNumber
}

func callFromRow(row sqlcgen.PhoneCall) Call {
	return Call{
		ID: row.ID, OperationID: row.OperationID, RootOperationID: derefStr(row.RootOperationID),
		OrgID: row.OrgID, Mode: row.Mode, MandateID: derefStr(row.MandateID), TaskID: derefStr(row.TaskID),
		AgentID: derefStr(row.AgentID), ContactID: derefStr(row.ContactID), PhoneNumberID: derefStr(row.PhoneNumberID),
		Direction: row.Direction, Status: row.Status, ErrorCode: row.ErrorCode, ProviderCallID: row.ProviderCallID,
		From: row.FromNumber, To: row.ToNumber, AttemptedAt: row.AttemptedAt,
		StartedAt: row.StartedAt, EndedAt: row.EndedAt, DurationMs: row.DurationMs,
		EndReason: row.EndReason, Summary: row.Summary, Voicemail: row.Voicemail,
		Consent: row.Consent, ConsentAtMs: row.ConsentAtMs,
		RecordingStatus: row.RecordingStatus, RecordingKey: row.RecordingKey, RecordingBytes: row.RecordingBytes,
		RecordingSource: row.RecordingSource, RecordingAttempts: int(row.RecordingAttempts),
		TakenOverBy: derefStr(row.TakenOverBy), TakenOverAt: row.TakenOverAt, EndedBy: derefStr(row.EndedBy),
		RetainUntil: row.RetainUntil, Sensitive: row.Sensitive, UpdatedAt: row.UpdatedAt,
	}
}

func callNoteFromRow(row sqlcgen.PhoneCallNote, callID string) CallNote {
	return CallNote{
		ID: row.ID, CallID: callID, AuthorActor: row.AuthorActorID, Body: row.Body,
		AtMs: row.AtMs, CreatedAt: row.CreatedAt, DeliveredAt: row.DeliveredAt,
	}
}

// CallerJob is the open job an inbound caller belongs to.
type CallerJob struct {
	MandateID string
	Objective string
}

// OpenJobForCaller finds the open job a caller belongs to: the one open job
// reaching them, whether it called them or is texting with them. A caller the
// workspace has never dealt with, or whose jobs are all finished, has none
// (ErrNotFound). So does a caller two or more open jobs are reaching: the call
// could be about either, and guessing would put one job's caller on another.
func (s *Store) OpenJobForCaller(ctx context.Context, orgID, mode, from string) (CallerJob, error) {
	identity, err := s.q.FindContactIdentity(ctx, sqlcgen.FindContactIdentityParams{OrgID: orgID, Mode: mode, Kind: "phone", Value: from})
	if errors.Is(err, pgx.ErrNoRows) {
		return CallerJob{}, ErrNotFound
	}
	if err != nil {
		return CallerJob{}, fmt.Errorf("storage: find caller %s: %w", from, err)
	}
	called, err := s.q.OpenCallJobsForContact(ctx, sqlcgen.OpenCallJobsForContactParams{OrgID: orgID, Mode: mode, ContactID: &identity.ContactID})
	if err != nil {
		return CallerJob{}, fmt.Errorf("storage: find caller's job: %w", err)
	}
	texting, err := s.ListContactOpenJobs(ctx, identity.ContactID, orgID, mode)
	if err != nil {
		return CallerJob{}, err
	}
	jobs := make(map[string]CallerJob, len(called)+len(texting))
	for _, j := range called {
		jobs[j.ID] = CallerJob{MandateID: j.ID, Objective: j.Objective}
	}
	for _, j := range texting {
		jobs[j.MandateID] = CallerJob{MandateID: j.MandateID, Objective: j.Objective}
	}
	if len(jobs) != 1 {
		return CallerJob{}, ErrNotFound
	}
	for _, j := range jobs {
		return j, nil
	}
	return CallerJob{}, ErrNotFound
}
