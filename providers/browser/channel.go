package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// channel is the execute half. browser.run's only mutation is the store-backed
// run claim — no vendor call happens here, so every replay is deterministic
// and there is no indeterminate placement path. get_run and cancel_run answer
// from the store the runtime maintains, proving ownership first.
type channel struct {
	store  RunStore
	clock  shadway.Clock
	bounds bounds
}

var _ shadway.Channel = (*channel)(nil)

func (c *channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	switch ex.Action.Name {
	case ActionRun:
		return c.executeRun(ctx, ex)
	case ActionGetRun:
		return c.executeGetRun(ctx, ex)
	case ActionCancelRun:
		return c.executeCancelRun(ctx, ex)
	default:
		// Unreachable behind the bound vocabulary; kept for direct callers.
		return shadway.Result{}, fmt.Errorf("browser: unknown action %q", ex.Action.Name)
	}
}

// executeRun durably places the run under the two-phase claim.
func (c *channel) executeRun(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	if ex.IdempotencyKey == "" {
		return shadway.Result{}, fmt.Errorf("browser: %s requires an idempotency key", ex.Action.Name)
	}
	startURL := stringParam(ex.Action.Params, "start_url")
	if !validStartURL(startURL) {
		return shadway.Result{OK: false, Err: ErrCodeInvalidURL}, nil
	}
	candidate := c.newRecord(ex, startURL)

	rec, err := c.store.GetRun(ctx, ex.IdempotencyKey)
	switch {
	case err == nil:
		return resume(rec, candidate)
	case !errors.Is(err, ErrNotFound):
		return shadway.Result{}, err
	default:
		current, claimed, claimErr := c.store.ClaimRun(ctx, candidate)
		if claimErr != nil {
			return shadway.Result{}, claimErr
		}
		if !claimed {
			return resume(current, candidate)
		}
		return placedResult(current), nil
	}
}

// resume handles an operation id already present in the store. The placement
// result is stable by design: whatever lifecycle the run has since reached, a
// replay of browser.run reports the original placement (that is what
// browser.get_run is for).
func resume(rec, candidate RunRecord) (shadway.Result, error) {
	// A replay MUST reproduce the original payload — the loop re-drives the same
	// logical action. A different payload under one operation id is a wiring
	// bug, refused as a definitive integrity failure rather than a second run.
	if candidate.RequestHash != rec.RequestHash {
		return shadway.Result{OK: false, Err: ErrCodeRunRejected}, nil
	}
	return placedResult(rec), nil
}

// executeGetRun reads a run's current state from the store — never the vendor.
// Ownership is proven first: a run is readable only by the task that placed it.
func (c *channel) executeGetRun(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	rec, res, err := c.ownedRun(ctx, ex)
	if err != nil || res != nil {
		return deref(res), err
	}
	output := map[string]any{
		"run_id":           rec.RunID,
		"run_status":       rec.Status,
		"steps_taken":      rec.StepsTaken,
		"replay_available": rec.ReplayAvailable,
	}
	labels := map[string]shadway.SecurityLabel{
		"run_id":           trustedPublic(),
		"run_status":       trustedPublic(),
		"steps_taken":      trustedPublic(),
		"replay_available": trustedPublic(),
	}
	if rec.CurrentURL != "" {
		// Web-derived: whatever page the run wandered to named this.
		output["current_url"] = rec.CurrentURL
		labels["current_url"] = untrustedPublic()
	}
	if rec.ResultSummary != "" {
		// Sub-agent-authored over untrusted web content.
		output["result_summary"] = rec.ResultSummary
		labels["result_summary"] = untrustedPublic()
	}
	if rec.ErrorCode != "" {
		output["error_code"] = rec.ErrorCode
		labels["error_code"] = trustedPublic()
	}
	return shadway.Result{OK: true, Output: output, OutputLabels: labels, Proof: runProof(rec)}, nil
}

// executeCancelRun stamps a durable cancel request. The runtime observes the
// stamp before its next computer action; a run that already settled returns
// its terminal status untouched.
func (c *channel) executeCancelRun(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	rec, res, err := c.ownedRun(ctx, ex)
	if err != nil || res != nil {
		return deref(res), err
	}
	canceled, err := c.store.RequestCancel(ctx, rec.OperationID)
	if err != nil {
		return shadway.Result{}, err
	}
	return shadway.Result{
		OK: true,
		Output: map[string]any{
			"run_id":     canceled.RunID,
			"run_status": canceled.Status,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"run_id":     trustedPublic(),
			"run_status": trustedPublic(),
		},
		Proof: runProof(canceled),
	}, nil
}

// ownedRun resolves the run_id parameter and proves the caller placed it. This
// capability runs no per-task credential, so the operation-id ↔ task binding
// is the whole ownership check: an unknown or foreign run fails identically,
// so run ids cannot be probed across tasks.
func (c *channel) ownedRun(ctx context.Context, ex shadway.Execution) (RunRecord, *shadway.Result, error) {
	rec, err := c.store.GetRunByID(ctx, stringParam(ex.Action.Params, "run_id"))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return RunRecord{}, &shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
		}
		return RunRecord{}, nil, err
	}
	task := taskIDFromKey(ex.IdempotencyKey)
	if task == "" || rec.TaskID == "" || task != rec.TaskID {
		return RunRecord{}, &shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
	}
	return rec, nil, nil
}

// newRecord captures the intent row for a fresh placement: the model-authored
// request, the authority projection, and the runtime-owned bounds snapshot.
func (c *channel) newRecord(ex shadway.Execution, startURL string) RunRecord {
	objective := stringParam(ex.Action.Params, "objective")
	rec := RunRecord{
		OperationID:        ex.IdempotencyKey,
		TaskID:             taskIDFromKey(ex.IdempotencyKey),
		ParentOperationID:  ex.ParentOperationID,
		OriginInvocationID: ex.OriginInvocationID,
		Status:             RunQueued,
		Objective:          objective,
		StartURL:           startURL,
		ProtectedAliases:   normalizedStringListParam(ex.Action.Params, "protected_aliases"),
		Prohibitions:       append([]string(nil), ex.Authority.Prohibitions...),
		MaxSpendMinor:      ex.Authority.MaxSpendMinor,
		MaxSteps:           c.bounds.maxSteps,
		MaxMinutes:         c.bounds.maxMinutes,
		AllowedDomains:     append([]string(nil), c.bounds.allowedDomains...),
		ViewportWidth:      c.bounds.viewportWidth,
		ViewportHeight:     c.bounds.viewportHeight,
		CreatedAt:          c.clock.Now().UTC(),
	}
	rec.RequestHash = requestHash(objective, startURL, rec.ProtectedAliases)
	return rec
}

// requestHash is the SHA-256 over the canonical request fields. It proves a
// replay reproduces the same logical run before anything is compared.
func requestHash(objective, startURL string, protectedAliases []string) string {
	var b strings.Builder
	b.WriteString(objective)
	b.WriteByte(0)
	b.WriteString(startURL)
	for _, alias := range protectedAliases {
		b.WriteByte(0)
		b.WriteString(alias)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func normalizedStringListParam(params map[string]any, key string) []string {
	var values []string
	switch raw := params[key].(type) {
	case []string:
		for _, value := range raw {
			if value != "" {
				values = append(values, value)
			}
		}
	case []any:
		for _, item := range raw {
			if value, ok := item.(string); ok && value != "" {
				values = append(values, value)
			}
		}
	}
	slices.Sort(values)
	return slices.Compact(values)
}

// validStartURL admits only absolute http(s) URLs with a host. Everything else
// — javascript:, file:, data:, scheme-relative — is a recorded rejection
// before any state exists.
func validStartURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// placedResult renders the stable placement: the run id and "queued",
// identical on every replay regardless of the run's later lifecycle.
func placedResult(rec RunRecord) shadway.Result {
	res := shadway.Result{
		OK: true,
		Output: map[string]any{
			"run_id":     rec.RunID,
			"run_status": RunQueued,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"run_id":     trustedPublic(),
			"run_status": trustedPublic(),
		},
		Proof: runProof(rec),
	}
	// The run is a durable operation. Report its operation handle so the parent
	// treats the placement as an open operation to wait on, not a finished action.
	if rec.RootOperationID != "" {
		res.Operation = &shadway.OperationPlacement{
			ID: rec.RootOperationID, Kind: ActionRun, Status: RunQueued,
		}
	}
	return res
}

func runProof(rec RunRecord) string { return "browser://run/" + rec.RunID }

func trustedPublic() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
}

func untrustedPublic() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic}
}

// deref unwraps the optional recorded result ownedRun produced.
func deref(res *shadway.Result) shadway.Result {
	if res == nil {
		return shadway.Result{}
	}
	return *res
}

// taskIDFromKey derives the owning task from the loop's key shape
// "exec:{task}:{wake}:{idx}" ("" when the key is foreign).
func taskIDFromKey(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "exec" {
		return ""
	}
	return parts[1]
}

// stringParam is a nil-safe reader; the proxy validated shape already.
func stringParam(params map[string]any, key string) string {
	s, _ := params[key].(string)
	return s
}
