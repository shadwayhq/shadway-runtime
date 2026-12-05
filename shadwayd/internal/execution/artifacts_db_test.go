package execution_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/execution"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func artifactOutcome() channel.ExecuteOutcome {
	return channel.ExecuteOutcome{Result: shadway.Result{
		OK: true, Output: map[string]any{"message_id": "m1"},
		Artifacts: []artifact.Pending{{
			Kind: artifact.KindEmailAttachment, MediaType: "text/plain", Filename: "terms.txt",
			Source: artifact.Source{
				SourceInstanceID: "src_gmail_test", ExternalID: "m1/att1",
				RetrievedAt: time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC),
				Security:    artifact.SourceSecurity{Classification: artifact.ClassificationConfidential},
			},
			Content: artifact.FromBytes([]byte("No repayment is required on withdrawal.")),
		}},
	}}
}

// TestExecuteStoresArtifacts proves a result's pending artifacts are stored
// inside the executor's step, replaced by handles in Output, and that a replay
// under the same operation id creates nothing new.
func TestExecuteStoresArtifacts(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	objects := memstore.New()
	store, err := artifactstore.New(artifactstore.Deps{DB: s, Objects: objects, Clock: clk},
		artifactstore.Config{MaxBytes: 1 << 20, MaxInlineTextBytes: 1 << 10, SignedURLTTL: time.Minute})
	if err != nil {
		t.Fatalf("artifact store: %v", err)
	}
	proxy := newScriptedProxy(artifactOutcome())
	e, err := execution.New(execution.Deps{Proxy: proxy, Store: s, Artifacts: store, Clock: clk, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("build executor: %v", err)
	}
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)

	outcome, err := e.Execute(ctx, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !outcome.Result.OK || len(outcome.Result.Artifacts) != 0 {
		t.Fatalf("outcome = %+v; want OK with no pending artifacts", outcome.Result)
	}
	handles, ok := outcome.Result.Output[execution.OutputArtifactsKey].([]map[string]any)
	if !ok || len(handles) != 1 {
		t.Fatalf("Output[artifacts] = %#v; want one handle", outcome.Result.Output[execution.OutputArtifactsKey])
	}
	wantID := ids.Derived("art", req.IdempotencyKey, 0)
	if handles[0]["artifact_id"] != wantID || handles[0]["text_status"] != string(artifactstore.TextExtracted) {
		t.Fatalf("handle = %v; want id %s with extracted text", handles[0], wantID)
	}
	if outcome.Result.OutputLabels[execution.OutputArtifactsKey].Integrity != shadway.IntegrityTrusted {
		t.Fatalf("handles are not labelled trusted: %+v", outcome.Result.OutputLabels)
	}
	stored, err := s.GetArtifact(ctx, wantID, orgID, "test")
	if err != nil || stored.TaskID != taskID || stored.Source.Security.Classification != artifact.ClassificationConfidential {
		t.Fatalf("stored artifact = %+v, %v", stored, err)
	}
	// The body is text/plain, so its extracted text is byte-identical to the
	// body and dedupes onto the same blob: exactly one object is written.
	if objects.Len() != 1 {
		t.Fatalf("objects = %d; want 1", objects.Len())
	}

	// A replay adopts the resolved intent; nothing is dispatched or stored again.
	if _, err := e.Execute(ctx, req); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if proxy.dispatches != 1 || objects.Len() != 1 {
		t.Fatalf("replay dispatched %d times and left %d objects", proxy.dispatches, objects.Len())
	}
}

// TestExecuteWithoutArtifactStoreFailsClosed proves a result that carries
// artifacts is converted to a failed result with a stable code when no object
// store is configured, and that the intent still resolves.
func TestExecuteWithoutArtifactStoreFailsClosed(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	e := newExecutor(t, s, newScriptedProxy(artifactOutcome()), clk)
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)
	outcome, err := e.Execute(ctx, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if outcome.Result.OK || outcome.Result.Err != execution.CodeArtifactUnavailable || len(outcome.Result.Artifacts) != 0 {
		t.Fatalf("outcome = %+v; want failed with %s", outcome.Result, execution.CodeArtifactUnavailable)
	}
	if intent, err := s.GetEffectIntent(ctx, req.IdempotencyKey); err != nil || intent.State != storage.IntentResolved {
		t.Fatalf("intent = %+v err %v; want resolved", intent, err)
	}
}
