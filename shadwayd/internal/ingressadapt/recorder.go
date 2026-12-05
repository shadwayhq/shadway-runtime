package ingressadapt

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	epivocab "github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/epistemic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// isMessage reports whether an artifact kind is a received message, which
// ingress cites as a whole: the message is the counterparty's statement.
func isMessage(k artifact.Kind) bool {
	return k == artifact.KindEmailMessage || k == artifact.KindChatMessage || k == artifact.KindTranscript
}

// citeMessage writes the evidence span for one received message: the whole
// message, classified as correspondence. The sender is not verified here;
// counterparty verification raises authenticity in a later pass.
func (r *Recorder) citeMessage(ctx context.Context, scope artifact.Scope, taskID, opID string, index int, p artifact.Pending, h artifactstore.HandleView) (shadway.EvidenceRef, error) {
	obj := epistemic.Object{Kind: p.Kind, Filename: p.Filename, URI: p.Source.URI, CreatedBy: "ingress"}
	return r.evidence.Cite(ctx, epistemic.Span{
		ID: epistemic.DerivedEvidenceID(opID, index), Scope: scope, TaskID: taskID,
		Locator: artifact.Locator{ArtifactID: h.ArtifactID, WholeDocument: true},
		Quality: epistemic.Classify(obj, epistemic.SourceHints{
			InstanceKind: "ingress", AuthenticityFloor: epivocab.AuthenticityUnverified,
		}),
		CreatedBy: "ingress", OperationID: opID,
		OriginGroup: epistemic.OriginGroup(obj, h.SHA256, "", p.Source.ExternalID),
	})
}

// Recorder persists an inbound event with the tenant it was routed to. The SDK
// Recorder port carries no tenant, so a routed event's org and mode are recovered
// from its task's mandate; a true orphan (no task) is recorded with null tenant,
// which is the honest record of "we could not place it".
type Recorder struct {
	store     *storage.Store
	artifacts artifactstore.Ingestor
	evidence  *epistemic.Writer
}

var _ ingress.Recorder = (*Recorder)(nil)

// NewRecorder binds the recorder to the store. artifacts stores the objects an
// event carries; nil means no object store is configured, and an event that
// carries artifacts then fails to record. evidence writes one evidence span
// per received message artifact; nil means messages are stored as artifacts
// with no evidence row.
func NewRecorder(store *storage.Store, artifacts artifactstore.Ingestor, evidence *epistemic.Writer) *Recorder {
	return &Recorder{store: store, artifacts: artifacts, evidence: evidence}
}

// Record writes the event, scoped when a task owns it. Idempotent on (provider,
// provider event id) via the store, so a redelivered route never doubles a row.
//
// A routed event also emits external_event.received on its mandate's stream, in
// the same transaction as the stored occurrence, so a waiting mandate's watcher
// learns the reply landed. A true orphan has no mandate to notify: it is recorded
// with a null tenant and emits nothing.
//
// Artifacts that arrived with a routed event are stored before the event is
// recorded, and their handles are written to Payload["artifacts"]. An orphan's
// artifacts are dropped: there is no mandate to hold them. An event's
// artifacts are never serialized.
func (r *Recorder) Record(ctx context.Context, ev shadway.ExternalEvent) error {
	if ev.TaskID == "" {
		ev.Artifacts = nil
		return r.store.Record(ctx, ev)
	}
	tm, err := r.store.LoadMandateForTask(ctx, ev.TaskID)
	if err != nil {
		return err
	}
	if len(ev.Artifacts) != 0 {
		scope := artifact.Scope{OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID}
		opID := "ingress:" + ev.Provider + ":" + ev.ProviderEventID
		handles, err := artifactstore.IngestAll(ctx, r.artifacts, scope, ev.TaskID, opID, ev.Artifacts)
		if err != nil {
			return fmt.Errorf("ingressadapt: store artifacts of %s/%s: %w", ev.Provider, ev.ProviderEventID, err)
		}
		maps := artifactstore.HandleMaps(handles)
		if r.evidence != nil {
			for i, p := range ev.Artifacts {
				if !isMessage(p.Kind) {
					continue
				}
				ref, err := r.citeMessage(ctx, scope, ev.TaskID, opID, i, p, handles[i])
				if err != nil {
					return fmt.Errorf("ingressadapt: cite message %d of %s/%s: %w", i, ev.Provider, ev.ProviderEventID, err)
				}
				maps[i]["evidence_id"] = ref.ID
			}
		}
		payload := make(map[string]any, len(ev.Payload)+1)
		for k, v := range ev.Payload {
			payload[k] = v
		}
		payload["artifacts"] = maps
		ev.Payload = payload
		ev.Artifacts = nil
	}
	received, err := receivedEvent(tm.OrgID, tm.Mode, tm.MandateID, ev)
	if err != nil {
		return err
	}
	return r.store.RecordScopedEvent(ctx, tm.OrgID, tm.Mode, ev, received)
}

// receivedEvent shapes the external_event.received public event for a routed
// occurrence. The payload is the provider-normalized, secret-free view the
// contract carries; the dedupe key is the delivery identity, so a redelivery
// appends the event at most once.
func receivedEvent(orgID, mode, mandateID string, ev shadway.ExternalEvent) (outbox.Event, error) {
	payload := ev.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	data, err := json.Marshal(gen.ExternalEventData{
		ExternalEvent: gen.ExternalOccurrence{
			Type: ev.Kind, Payload: payload, ReceivedAt: ev.ReceivedAt.UTC(),
		},
	})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("ingressadapt: marshal external event data: %w", err)
	}
	return outbox.Event{
		OrgID: orgID, Mode: mode, MandateID: mandateID,
		Type: outbox.TypeExternalEventReceived, Data: data, OccurredAt: ev.ReceivedAt.UTC(),
		DedupeKey: "external_event.received:" + ev.Provider + ":" + ev.ProviderEventID,
	}, nil
}
