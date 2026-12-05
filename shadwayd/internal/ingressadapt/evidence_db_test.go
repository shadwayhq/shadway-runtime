package ingressadapt_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	epivocab "github.com/shadwayhq/shadway-runtime/epistemic"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/epistemic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// TestRecordStoresMessageAsEvidence proves a routed event's message artifact
// is stored, cited as one whole-message evidence span classified as
// unverified correspondence, and that its handle in the payload names the
// evidence row. A redelivery writes nothing new.
func TestRecordStoresMessageAsEvidence(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	clk := fixedClock{t: time.Date(2026, 8, 21, 9, 0, 0, 0, time.UTC)}
	store, err := artifactstore.New(artifactstore.Deps{DB: s, Objects: memstore.New(), Clock: clk},
		artifactstore.Config{MaxBytes: 1 << 20, MaxInlineTextBytes: 1 << 10, SignedURLTTL: time.Minute})
	if err != nil {
		t.Fatalf("artifact store: %v", err)
	}
	r := ingressadapt.NewRecorder(s, store, epistemic.NewWriter(s, store))

	orgID, taskID := seedRunnableTask(t, s, pool)
	body := "We are checking with NSF about whether the award can be reversed."
	ev := shadway.ExternalEvent{
		Provider: "mailbox", ProviderEventID: ids.New("evt"), Capability: "mailbox",
		Kind: "mailbox.received", TaskID: taskID, CorrelationKey: "thread:t1",
		Payload: map[string]any{"from": "nelson@example.edu"}, ReceivedAt: clk.Now(),
		Artifacts: []artifact.Pending{{
			Kind: artifact.KindEmailMessage, MediaType: "text/plain", Filename: "Re: S-STEM award",
			Source: artifact.Source{
				SourceInstanceID: "src_gmail_test", ExternalID: "msg-1", URI: "gmail://message/msg-1",
				RetrievedAt: clk.Now(), Security: artifact.SourceSecurity{Classification: artifact.ClassificationConfidential},
			},
			Text: body,
		}},
	}
	if err := r.Record(ctx, ev); err != nil {
		t.Fatalf("record: %v", err)
	}

	opID := "ingress:mailbox:" + ev.ProviderEventID
	artifactID := ids.Derived("art", opID, 0)
	evidenceID := epistemic.DerivedEvidenceID(opID, 0)
	e, err := s.GetEvidence(ctx, evidenceID, orgID, "test")
	if err != nil {
		t.Fatalf("evidence row: %v", err)
	}
	if e.ArtifactID != artifactID || !e.Locator.WholeDocument || e.CreatedBy != "ingress" || e.TaskID != taskID {
		t.Fatalf("evidence = %+v; want whole-document span on %s by ingress", e, artifactID)
	}
	if e.Quality.SourceClass != epivocab.SourceCorrespondence || e.Quality.Authenticity != epivocab.AuthenticityUnverified {
		t.Fatalf("quality = %+v; want unverified correspondence", e.Quality)
	}
	if e.Classification != artifact.ClassificationConfidential || e.Excerpt != body || e.OriginGroup != "message:msg-1" {
		t.Fatalf("classification/excerpt/origin = %s/%q/%s", e.Classification, e.Excerpt, e.OriginGroup)
	}

	rows, err := s.ListArtifactEvidence(ctx, artifactID, orgID, "test")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListArtifactEvidence = %d rows, %v; want 1", len(rows), err)
	}
	if err := r.Record(ctx, ev); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if rows, _ := s.ListArtifactEvidence(ctx, artifactID, orgID, "test"); len(rows) != 1 {
		t.Fatalf("redelivery wrote %d evidence rows; want 1", len(rows))
	}
}
