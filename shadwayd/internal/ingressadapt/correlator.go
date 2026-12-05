// Package ingressadapt binds the SDK ingress ports that need application state —
// the Correlator that places an inbound event on a task, and the Recorder that
// scopes it to a tenant — to shadwayd's storage. The pipeline itself (dedupe,
// wake) is the SDK's; this package answers the two questions only the app can:
// "whose event is this?" and "what tenant does it belong to?".
package ingressadapt

import (
	"context"
	"errors"
	"strings"

	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Capability namespaces the correlator scopes, matching the bound providers'
// descriptor capabilities.
const (
	capabilityEmail   = "email"
	capabilityMailbox = "mailbox"
	capabilityPhone   = "phone"
	capabilitySMS     = "sms"
)

// Correlator resolves an inbound event's candidate keys to the task it concerns,
// tenant-scoped so a forgeable email header can never wake another tenant's task.
type Correlator struct {
	store *storage.Store
}

var _ ingress.Correlator = (*Correlator)(nil)

// NewCorrelator binds the correlator to the store.
func NewCorrelator(store *storage.Store) *Correlator { return &Correlator{store: store} }

// Correlate places an event by capability. An unrecognized capability, or keys
// that resolve to nothing, yield ("", "", nil) — a normal orphan, not an error;
// an error means the lookup itself failed and the delivery should be retried.
func (c *Correlator) Correlate(ctx context.Context, capability string, keys []string) (string, string, error) {
	switch capability {
	case capabilityEmail:
		return c.correlateEmail(ctx, keys)
	case capabilityMailbox:
		return c.correlateMailbox(ctx, keys)
	case capabilityPhone:
		return c.correlatePhone(ctx, keys)
	case capabilitySMS:
		return correlateSMS(keys)
	default:
		return "", "", nil
	}
}

// correlatePhone resolves an outbound call event to the task that placed it. It
// tries the Retell call id first (the owning phone_calls row is itself the tenant
// scope, so no separate account step), then the Shadway operation id echoed in
// the call metadata — which also closes the race where an early call_started
// beats the create response: when the row is found by operation id but has no
// provider call id yet, the id from the event is adopted onto it. An inbound
// event that matches only a number key resolves to no task (v1 records inbound as
// a tenant-scoped orphan), so it wakes nothing.
func (c *Correlator) correlatePhone(ctx context.Context, keys []string) (string, string, error) {
	providerCallID := prefixedValue(keys, "call:")

	for _, key := range keys {
		if id, ok := strings.CutPrefix(key, "call:"); ok {
			rec, err := c.store.GetPhoneCallByProviderID(ctx, id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", "", err
			}
			if rec.TaskID == "" {
				continue
			}
			return rec.TaskID, key, nil
		}
		if id, ok := strings.CutPrefix(key, "callback:"); ok {
			// Someone called the workspace back. The job is the one recorded on
			// the call when it was answered, never anything the caller supplied.
			call, err := c.store.GetCallByProviderID(ctx, id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", "", err
			}
			if call.Direction != "inbound" || call.MandateID == "" {
				continue
			}
			run, err := c.store.LatestMandateRun(ctx, call.MandateID)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", "", err
			}
			return run.TaskID, key, nil
		}
		if opID, ok := strings.CutPrefix(key, "operation:"); ok {
			rec, err := c.store.GetPhoneCall(ctx, opID)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", "", err
			}
			// Adopt the provider call id when the row predates it — a webhook that
			// arrived before the create response was persisted.
			if rec.ProviderCallID == "" && providerCallID != "" {
				if _, err := c.store.AdvancePhoneCall(ctx, opID, storage.PhoneCallUpdate{ProviderCallID: providerCallID}); err != nil {
					return "", "", err
				}
			}
			if rec.TaskID == "" {
				continue
			}
			return rec.TaskID, key, nil
		}
	}
	return "", "", nil
}

// correlateSMS places an inbound text on the task the SMS router chose. Only
// that router emits sms events (no webhook translator does), and it resolves
// the task from the conversation's own job links and the mandate's latest
// run, so the key is never sender-supplied and needs no second lookup here.
func correlateSMS(keys []string) (string, string, error) {
	if taskID := prefixedValue(keys, "task:"); taskID != "" {
		return taskID, "task:" + taskID, nil
	}
	return "", "", nil
}

// prefixedValue returns the value of the first key carrying prefix, or "".
func prefixedValue(keys []string, prefix string) string {
	for _, key := range keys {
		if v, ok := strings.CutPrefix(key, prefix); ok {
			return v
		}
	}
	return ""
}

// correlateEmail resolves a Resend delivery to the send it concerns through the
// email_messages row keyed by the Resend id. The id is globally unique to one
// send, so the owning row is itself the tenant scope — no separate account step.
func (c *Correlator) correlateEmail(ctx context.Context, keys []string) (string, string, error) {
	for _, key := range keys {
		id, ok := strings.CutPrefix(key, "message:")
		if !ok {
			continue
		}
		msg, err := c.store.GetEmailMessageByProviderID(ctx, id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		if msg.TaskID == "" {
			continue
		}
		return msg.TaskID, key, nil
	}
	return "", "", nil
}

// correlateMailbox resolves an inbound message, tenant-scoped. It first resolves
// the account key (the connection the message actually arrived in) to its
// inbox, then searches the remaining keys — thread, RFC parent, message — for a
// task correlation within that tenant only. In-Reply-To and References are
// attacker-controllable, so an event whose account does not resolve, or whose
// ids match only another tenant's correlations, is an orphan and wakes nothing.
//
// A job reads replies only in the inbox it sends from (its mailbox pin). The
// same thread can reach a teammate's inbox when they were copied; that copy is
// theirs, not the job's, so it is skipped rather than waking the job.
func (c *Correlator) correlateMailbox(ctx context.Context, keys []string) (string, string, error) {
	inbox, ok, err := c.resolveMailboxAccount(ctx, keys)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", nil
	}
	for _, key := range keys {
		if strings.HasPrefix(key, "account:") {
			continue
		}
		taskID, err := c.store.LookupCorrelation(ctx, inbox.OrgID, inbox.Mode, capabilityMailbox, key)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		pin, err := c.store.GetTaskResourcePin(ctx, taskID, capabilityMailbox)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		if pin.ResourceID != inbox.ID {
			continue
		}
		return taskID, key, nil
	}
	return "", "", nil
}

// resolveMailboxAccount resolves the first account key to its inbox. ok is false
// when no account key is present or none names an active inbox — either way the
// event cannot be safely scoped, so the caller treats it as an orphan.
func (c *Correlator) resolveMailboxAccount(ctx context.Context, keys []string) (storage.ManagedResource, bool, error) {
	for _, key := range keys {
		connID, found := strings.CutPrefix(key, "account:")
		if !found {
			continue
		}
		res, err := c.store.GetEmailInboxByConnectionID(ctx, connID)
		if errors.Is(err, storage.ErrNotFound) {
			return storage.ManagedResource{}, false, nil
		}
		if err != nil {
			return storage.ManagedResource{}, false, err
		}
		return res, true, nil
	}
	return storage.ManagedResource{}, false, nil
}
