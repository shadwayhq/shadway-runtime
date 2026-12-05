package browserbind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// runStore adapts the app's browser_runs persistence to the provider's
// RunStore port. It resolves the tenant scope and the reasoning model from the
// record's task at claim time, so the provider never sees a tenant id or a
// model string — only the run record it authored.
type runStore struct {
	store        *storage.Store
	defaultModel string
}

var _ browser.RunStore = (*runStore)(nil)

// GetRun returns the run record for an operation id.
func (a *runStore) GetRun(ctx context.Context, operationID string) (browser.RunRecord, error) {
	rec, err := a.store.GetBrowserRun(ctx, operationID)
	if errors.Is(err, storage.ErrNotFound) {
		return browser.RunRecord{}, browser.ErrNotFound
	}
	if err != nil {
		return browser.RunRecord{}, err
	}
	return toRecord(rec), nil
}

// ClaimRun reserves the operation id: it resolves the tenant and the pinned
// reasoning model from the task and inserts the record once (the storage layer
// mints the brn_ id). The returned bool is true only for the caller whose
// insert took the row.
func (a *runStore) ClaimRun(ctx context.Context, rec browser.RunRecord) (browser.RunRecord, bool, error) {
	tm, err := a.store.LoadMandateForTask(ctx, rec.TaskID)
	if err != nil {
		return browser.RunRecord{}, false, fmt.Errorf("browserbind: resolve tenant for task %s: %w", rec.TaskID, err)
	}
	rec.MaxMinutes, err = effectiveBrowserMinutes(ctx, a.store, tm.OrgID, tm.Mode, rec.MaxMinutes)
	if err != nil {
		return browser.RunRecord{}, false, err
	}
	agentID, model, err := a.reasonerModel(ctx, rec.TaskID)
	if err != nil {
		return browser.RunRecord{}, false, err
	}
	bounds := marshalBounds(rec, model)
	saved, op, inserted, err := a.store.ClaimBrowserRunWithOperation(ctx, storage.NewBrowserRun{
		OperationID: rec.OperationID, OrgID: tm.OrgID, Mode: tm.Mode,
		TaskID: rec.TaskID, AgentID: agentID,
		Objective: rec.Objective, StartURL: rec.StartURL,
		ProtectedAliases: rec.ProtectedAliases,
		Prohibitions:     rec.Prohibitions, MaxSpendMinor: rec.MaxSpendMinor,
		MaxSteps: rec.MaxSteps, MaxMinutes: rec.MaxMinutes,
		AllowedDomains: rec.AllowedDomains,
		ViewportWidth:  rec.ViewportWidth, ViewportHeight: rec.ViewportHeight,
		Model: model, RequestHash: rec.RequestHash,
		ParentOperationID: rec.ParentOperationID, OriginInvocationID: rec.OriginInvocationID,
	}, tm.MandateID, bounds, 0)
	if err != nil {
		return browser.RunRecord{}, false, err
	}
	out := toRecord(saved)
	out.RootOperationID = op.ID
	return out, inserted, nil
}

// effectiveBrowserMinutes keeps a session within the current plan even when a
// queued run was placed before a plan boundary. The vendor accepts whole-minute
// timeouts, so round down rather than permit a partial minute over the ceiling.
func effectiveBrowserMinutes(ctx context.Context, store *storage.Store, orgID, mode string, requested int) (int, error) {
	if mode != "live" {
		return requested, nil
	}
	plan, err := store.GetPlanEntitlement(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) {
		// Organizations that never chose a plan keep their pre-billing limits.
		return requested, nil
	}
	if err != nil {
		return 0, fmt.Errorf("browserbind: resolve browser plan: %w", err)
	}
	if plan.Plan != billingplan.Sandbox {
		return requested, nil
	}
	minutes := plan.Limits.BrowserSessionSeconds / 60
	if minutes < 1 {
		return 0, &storage.PlanLimitError{Reason: "browser_session_seconds"}
	}
	if requested > int(minutes) {
		return int(minutes), nil
	}
	return requested, nil
}

// marshalBounds captures the run's runtime-owned bounds as the operation row's
// bounds snapshot. The browser driver still reads the typed browser_runs columns;
// this copy is for the operation view and future generic consumers.
func marshalBounds(rec browser.RunRecord, model string) []byte {
	b, _ := json.Marshal(map[string]any{
		"max_steps":       rec.MaxSteps,
		"max_minutes":     rec.MaxMinutes,
		"allowed_domains": rec.AllowedDomains,
		"viewport_width":  rec.ViewportWidth,
		"viewport_height": rec.ViewportHeight,
		"model":           model,
	})
	return b
}

// GetRunByID resolves the public brn_ handle.
func (a *runStore) GetRunByID(ctx context.Context, runID string) (browser.RunRecord, error) {
	rec, err := a.store.GetBrowserRunByID(ctx, runID)
	if errors.Is(err, storage.ErrNotFound) {
		return browser.RunRecord{}, browser.ErrNotFound
	}
	if err != nil {
		return browser.RunRecord{}, err
	}
	return toRecord(rec), nil
}

// RequestCancel stamps the durable cancel request.
func (a *runStore) RequestCancel(ctx context.Context, operationID string) (browser.RunRecord, error) {
	rec, err := a.store.RequestBrowserRunCancel(ctx, operationID)
	if errors.Is(err, storage.ErrNotFound) {
		return browser.RunRecord{}, browser.ErrNotFound
	}
	if err != nil {
		return browser.RunRecord{}, err
	}
	return toRecord(rec), nil
}

// reasonerModel resolves the browser reasoning model the task's mandate
// pinned, falling back to the deployment default. Decoding is lenient — an
// absent or unparseable config means defaults, matching the phone converger's
// treatment of the same field.
func (a *runStore) reasonerModel(ctx context.Context, taskID string) (agentID, model string, err error) {
	agentID, raw, err := a.store.TaskAgentCapabilityConfig(ctx, taskID)
	if err != nil {
		return "", "", fmt.Errorf("browserbind: resolve capability config for task %s: %w", taskID, err)
	}
	var config map[string]struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(raw, &config)
	if cfg, ok := config["browser"]; ok && cfg.Model != "" {
		return agentID, cfg.Model, nil
	}
	return agentID, a.defaultModel, nil
}

// toRecord projects a stored browser_runs row into the provider's RunRecord.
func toRecord(rec storage.BrowserRun) browser.RunRecord {
	return browser.RunRecord{
		OperationID: rec.OperationID, TaskID: rec.TaskID, RunID: rec.ID,
		RootOperationID: rec.RootOperationID,
		Status:          rec.Status, ErrorCode: rec.ErrorCode,
		Objective: rec.Objective, StartURL: rec.StartURL,
		ProtectedAliases: rec.ProtectedAliases,
		Prohibitions:     rec.Prohibitions, MaxSpendMinor: rec.MaxSpendMinor,
		MaxSteps: rec.MaxSteps, MaxMinutes: rec.MaxMinutes,
		AllowedDomains: rec.AllowedDomains,
		ViewportWidth:  rec.ViewportWidth, ViewportHeight: rec.ViewportHeight,
		StepsTaken: rec.StepsTaken, CurrentURL: rec.CurrentURL,
		ResultSummary:   rec.ResultSummary,
		ReplayAvailable: rec.SessionReplayRef != "",
		RequestHash:     rec.RequestHash, CreatedAt: rec.CreatedAt,
	}
}
