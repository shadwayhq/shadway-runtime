package billingsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// EventType is the Metronome event type every Shadway usage event carries.
const EventType = billing.UsageEventType

// billableUnits maps each priced meter to the only unit it may be recorded
// in. Everything else in usage_records is operational (quotas, reporting) and
// never reaches Metronome.
var billableUnits = map[string]string{
	"model_uncached_input_tokens":  "token",
	"model_output_tokens":          "token",
	"model_cache_read_tokens":      "token",
	"model_cache_write_tokens":     "token",
	"phone_connected_milliseconds": "millisecond",
	"browser_active_milliseconds":  "millisecond",
	"sms_outbound_segments":        "segment",
	"email_sent_count":             "count",
	"standard_search_count":        "count",
	"deep_search_count":            "count",
	"additional_us_number_periods": "month",
}

// exportedDimensions are the only dimensions sent to Metronome. The allowlist
// keeps prompts, provider evidence and credentials out of the billing stream.
var exportedDimensions = []string{"adapter", "model", "cache_lifetime"}

// pricedModel returns the model the rate card prices: the requested model,
// which is stable, rather than the vendor's served snapshot name. Rows
// recorded before the requested model was kept fall back to the served one.
func pricedModel(dimensions map[string]json.RawMessage) json.RawMessage {
	if requested, ok := dimensions["requested_model"]; ok {
		var value string
		if json.Unmarshal(requested, &value) == nil && value != "" {
			return requested
		}
	}
	return dimensions["model"]
}

// ExportStore is the outbox the exporter drains.
type ExportStore interface {
	LeaseBillingExports(context.Context, int32) (storage.BillingExportBatch, error)
	SettleBillingExports(ctx context.Context, token, state, reason string, usageIDs []string) error
	RetryBillingExports(ctx context.Context, token, reason string, usageIDs []string) error
	MarkBillingUsageExported(context.Context, []string) error
}

var _ ExportStore = (*storage.Store)(nil)

// Exporter delivers live usage to Metronome in batches of up to 100.
type Exporter struct {
	loop
	store  ExportStore
	ledger billing.Ledger
}

// NewExporter returns an exporter; call Start to run it.
func NewExporter(store ExportStore, ledger billing.Ledger, log *slog.Logger) *Exporter {
	e := &Exporter{store: store, ledger: ledger}
	e.loop = loop{name: "export", interval: 2 * time.Second, timeout: 45 * time.Second, pass: e.ExportOnce, log: log}
	return e
}

// ExportOnce leases one batch, skips what is not billable, and sends the
// rest in a single ingest call. It reports whether the batch was full, so the
// loop keeps draining a backlog without waiting.
func (e *Exporter) ExportOnce(ctx context.Context) (bool, error) {
	batch, err := e.store.LeaseBillingExports(ctx, 100)
	if err != nil || len(batch.Items) == 0 {
		return false, err
	}
	skipped := map[string][]string{}
	var (
		events []billing.UsageEvent
		sent   []string
		orgs   = map[string]struct{}{}
	)
	for _, item := range batch.Items {
		event, reason := toEvent(item)
		if reason != "" {
			skipped[reason] = append(skipped[reason], item.UsageID)
			continue
		}
		events = append(events, event)
		sent = append(sent, item.UsageID)
		orgs[item.OrgID] = struct{}{}
	}
	for reason, usageIDs := range skipped {
		if err := e.store.SettleBillingExports(ctx, batch.LeaseToken, storage.BillingExportSkipped, reason, usageIDs); err != nil {
			return false, err
		}
	}
	if len(events) > 0 {
		delivered, failed, err := e.ingest(ctx, events, sent)
		if len(failed) > 0 {
			// Transaction IDs are stable, so resending later cannot double-count
			// anything Metronome already accepted.
			err = errors.Join(err, e.store.RetryBillingExports(ctx, batch.LeaseToken, "ingest_failed", failed))
		}
		if len(delivered) > 0 {
			if settleErr := e.store.SettleBillingExports(ctx, batch.LeaseToken, storage.BillingExportDelivered, "", delivered); settleErr != nil {
				return false, errors.Join(err, settleErr)
			}
			orgIDs := make([]string, 0, len(orgs))
			for org := range orgs {
				orgIDs = append(orgIDs, org)
			}
			if markErr := e.store.MarkBillingUsageExported(ctx, orgIDs); markErr != nil {
				return false, errors.Join(err, markErr)
			}
		}
		if err != nil {
			return false, err
		}
	}
	return len(batch.Items) == 100, nil
}

// ingest sends the batch in one call. If that fails, it sends the first event
// alone: if Metronome rejects that too it is most likely unavailable, and the
// whole batch waits; otherwise one bad event is holding the batch back, so the
// rest go one at a time and only the rejected events wait.
func (e *Exporter) ingest(ctx context.Context, events []billing.UsageEvent, usageIDs []string) (delivered, failed []string, err error) {
	if err = e.ledger.Ingest(ctx, events); err == nil {
		return usageIDs, nil, nil
	}
	if len(events) == 1 {
		return nil, usageIDs, err
	}
	var errs []error
	for i, event := range events {
		if sendErr := e.ledger.Ingest(ctx, []billing.UsageEvent{event}); sendErr != nil {
			if i == 0 {
				return nil, usageIDs, sendErr
			}
			failed = append(failed, usageIDs[i])
			errs = append(errs, sendErr)
			continue
		}
		delivered = append(delivered, usageIDs[i])
	}
	return delivered, failed, errors.Join(errs...)
}

// toEvent maps one measurement to a Metronome event, or returns why it is not
// billable.
func toEvent(item storage.BillingExport) (billing.UsageEvent, string) {
	switch {
	case item.CustomerID == "" || item.ContractID == "":
		return billing.UsageEvent{}, "not_enrolled"
	case item.UsageStartedAt != nil && item.At.Before(*item.UsageStartedAt):
		return billing.UsageEvent{}, "before_enrollment"
	case item.CorrectionOf != "":
		return billing.UsageEvent{}, "correction_requires_review"
	case item.Units <= 0:
		return billing.UsageEvent{}, "zero_quantity"
	}
	unit, billable := billableUnits[item.Meter]
	if !billable {
		return billing.UsageEvent{}, "operational_meter"
	}
	if item.Unit != unit {
		return billing.UsageEvent{}, "unexpected_unit"
	}
	model := strings.HasPrefix(item.Meter, "model_")
	// Inference on a customer's own API key is paid by the customer directly.
	if model && item.CredentialOwner != "shadway" {
		return billing.UsageEvent{}, "customer_credential"
	}
	properties := map[string]any{
		"meter":      item.Meter,
		"quantity":   item.Units,
		"unit":       item.Unit,
		"mandate_id": item.MandateID,
	}
	for _, key := range exportedDimensions {
		raw, ok := item.Dimensions[key]
		if key == "model" {
			raw = pricedModel(item.Dimensions)
			ok = raw != nil
		}
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil || value == "" || len(value) > 256 {
			continue
		}
		properties[key] = value
	}
	if model && (properties["adapter"] == nil || properties["model"] == nil) {
		return billing.UsageEvent{}, "missing_model_dimensions"
	}
	return billing.UsageEvent{
		TransactionID: transactionID(item.UsageID),
		CustomerID:    item.CustomerID,
		EventType:     EventType,
		Timestamp:     item.At,
		Properties:    properties,
	}, ""
}

// transactionID is stable for a usage row forever, which is what makes every
// resend idempotent at Metronome.
func transactionID(usageID string) string {
	digest := sha256.Sum256([]byte("shadway:usage:v1:" + usageID))
	return "sw_" + hex.EncodeToString(digest[:])
}
