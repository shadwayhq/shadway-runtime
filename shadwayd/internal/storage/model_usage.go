package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ledger"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

type modelMeasurement struct {
	meter         string
	quantity      *int64
	cacheLifetime string
}

// RecordInference records a physical model completion outside the main task
// ledger, such as browser reasoning. All measurements and provider COGS commit
// together. The caller owns a stable per-call operation ID and completion time.
func (s *Store) RecordInference(ctx context.Context, taskID, operationID, evidence string, usage *shadway.InferenceUsage) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		scope, err := q.GetTaskScope(ctx, taskID)
		if err != nil {
			return fmt.Errorf("storage: scope inference: %w", err)
		}
		return recordInference(ctx, q, scope, taskID, operationID, evidence, usage)
	})
}

func recordInference(ctx context.Context, q *sqlcgen.Queries, scope sqlcgen.GetTaskScopeRow, taskID, operationID, evidence string, usage *shadway.InferenceUsage) error {
	// Historical attestations have no explicit native-accounting version. They
	// remain audit history and never become a retroactive customer charge.
	if usage == nil || usage.MeteringVersion == 0 || usage.Purpose == shadway.InferenceVoice {
		return nil
	}
	if usage.MeteringVersion != 1 || usage.CompletedAt == nil || usage.CompletedAt.IsZero() || operationID == "" {
		return errors.New("storage: incomplete model accounting identity")
	}
	if usage.CredentialOwner != "shadway" && usage.CredentialOwner != "customer" {
		return errors.New("storage: unknown model credential owner")
	}
	adapter, requested, ok := strings.Cut(usage.RequestedModel, "/")
	if !ok || adapter == "" || usage.Model == "" || usage.Purpose == "" {
		return errors.New("storage: incomplete model accounting dimensions")
	}
	measurements, err := inferenceMeasurements(usage)
	if err != nil {
		return err
	}
	identity, err := json.Marshal(struct {
		TaskID      string                   `json:"task_id"`
		OperationID string                   `json:"operation_id"`
		Purpose     shadway.InferencePurpose `json:"purpose"`
	}{TaskID: taskID, OperationID: operationID, Purpose: usage.Purpose})
	if err != nil {
		return fmt.Errorf("storage: encode inference identity: %w", err)
	}
	digest := sha256.Sum256(identity)
	key := "model:" + hex.EncodeToString(digest[:])
	for _, measurement := range measurements {
		if measurement.quantity == nil {
			continue
		}
		// Model is what the vendor reports serving, which may be a dated
		// snapshot or a router's pick. RequestedModel is the stable ID the agent
		// asked for, which is what the rate card prices.
		dimensions, err := json.Marshal(struct {
			Adapter        string                   `json:"adapter"`
			Model          string                   `json:"model"`
			RequestedModel string                   `json:"requested_model"`
			Purpose        shadway.InferencePurpose `json:"purpose"`
			CacheLifetime  string                   `json:"cache_lifetime,omitempty"`
			UsageReported  bool                     `json:"usage_reported"`
		}{Adapter: adapter, Model: usage.Model, RequestedModel: requested, Purpose: usage.Purpose, CacheLifetime: measurement.cacheLifetime, UsageReported: usage.UsageReported})
		if err != nil {
			return fmt.Errorf("storage: encode model dimensions: %w", err)
		}
		unit := "token"
		if measurement.meter == "model_call_count" {
			unit = "count"
		}
		if err := recordUsage(ctx, q, UsageRecord{
			MeasurementID: key + ":" + measurement.meter + ":" + measurement.cacheLifetime,
			OperationID:   operationID, OrgID: scope.OrgID, Mode: scope.Mode, MandateID: scope.MandateID,
			Meter: measurement.meter, Unit: unit, Units: *measurement.quantity,
			Capability: "model.inference", At: *usage.CompletedAt,
			CredentialOwner: usage.CredentialOwner, Dimensions: dimensions, EvidenceRef: evidence,
		}); err != nil {
			return err
		}
	}
	// Customer credentials generate native measurements but no Shadway-paid cost.
	if usage.CredentialOwner == "customer" {
		return nil
	}
	cost := ProviderCost{
		ComponentID: key + ":cost", OperationID: operationID, OrgID: scope.OrgID, Mode: scope.Mode,
		Provider: adapter, Kind: "model_inference", Currency: "USD", OccurredAt: *usage.CompletedAt,
		Unknown: usage.CostNanoUSD == nil,
	}
	if usage.CostNanoUSD != nil {
		if *usage.CostNanoUSD < 0 {
			return errors.New("storage: negative model cost requires a correction")
		}
		cost.AmountMicros = *usage.CostNanoUSD / 1000
		cost.AmountDecimal = big.NewRat(*usage.CostNanoUSD, 1_000_000_000).FloatString(9)
	}
	return recordProviderCost(ctx, q, cost)
}

func inferenceMeasurements(usage *shadway.InferenceUsage) ([]modelMeasurement, error) {
	one := int64(1)
	measurements := []modelMeasurement{{meter: "model_call_count", quantity: &one}}
	if !usage.UsageReported {
		return measurements, nil
	}
	quantities := []*int64{&usage.InputTokens, &usage.OutputTokens, usage.UncachedInputTokens,
		usage.CachedTokens, usage.CacheWriteTokens, usage.CacheWrite5mTokens, usage.CacheWrite1hTokens, usage.ReasoningTokens}
	for _, quantity := range quantities {
		if quantity != nil && *quantity < 0 {
			return nil, errors.New("storage: negative model token quantity")
		}
	}
	measurements = append(measurements,
		// The provider-native total and reasoning subset are operational details,
		// never additional priced input/output quantities.
		modelMeasurement{meter: "model_reported_input_tokens", quantity: &usage.InputTokens},
		modelMeasurement{meter: "model_output_tokens", quantity: &usage.OutputTokens},
		modelMeasurement{meter: "model_uncached_input_tokens", quantity: usage.UncachedInputTokens},
		modelMeasurement{meter: "model_cache_read_tokens", quantity: usage.CachedTokens},
		modelMeasurement{meter: "model_reasoning_tokens", quantity: usage.ReasoningTokens},
		modelMeasurement{meter: "model_cache_write_tokens", quantity: usage.CacheWrite5mTokens, cacheLifetime: "5m"},
		modelMeasurement{meter: "model_cache_write_tokens", quantity: usage.CacheWrite1hTokens, cacheLifetime: "1h"},
	)
	if usage.CacheWriteTokens != nil {
		remaining := *usage.CacheWriteTokens
		for _, quantity := range []*int64{usage.CacheWrite5mTokens, usage.CacheWrite1hTokens} {
			if quantity == nil {
				continue
			}
			if *quantity > remaining {
				return nil, errors.New("storage: inconsistent cache-write quantities")
			}
			remaining -= *quantity
		}
		if usage.CacheWrite5mTokens != nil && usage.CacheWrite1hTokens != nil && remaining != 0 {
			return nil, errors.New("storage: cache lifetimes do not reconcile")
		}
		if remaining > 0 || (usage.CacheWrite5mTokens == nil && usage.CacheWrite1hTokens == nil) {
			measurements = append(measurements, modelMeasurement{meter: "model_cache_write_tokens", quantity: &remaining, cacheLifetime: "unknown"})
		}
	}
	return measurements, nil
}

func entryInferences(entry ledger.Entry) []*shadway.InferenceUsage {
	var usages []*shadway.InferenceUsage
	if entry.Inference != nil {
		usages = append(usages, entry.Inference)
	}
	if entry.Verification != nil && entry.Verification.Inference != nil {
		usages = append(usages, entry.Verification.Inference)
	}
	return usages
}

func hasMeteredInference(entry ledger.Entry) bool {
	for _, usage := range entryInferences(entry) {
		if usage.MeteringVersion != 0 {
			return true
		}
	}
	return false
}
