package runtimeadapt

import (
	"context"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/epistemic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// classifyTextBytes bounds the leading text read from a fetched artifact to feed
// Classify's cheap content signals (signature blocks, statement language). It is
// larger than the stored excerpt bound because a signature block can sit past
// the first couple hundred runes of an agreement.
const classifyTextBytes = 4096

// Epistemics is the runtime's agent.EpistemicReader and agent.EpistemicWriter
// backed by shadwayd's Postgres. The reader loads a task's canonical issues,
// assertions, and needs into a bounded, deterministically ordered working set
// and staging; the writer commits a wake's staged records back idempotently.
//
// The writer is where the model-proposes/runtime-disposes rule reaches the
// epistemic layer: the resolver stages evidence spans (an artifact and a
// locator) and assertions that link to them, but it never sets a quality, an
// origin, a status, or a security label. Apply resolves every span to a real
// evidence row — classifying the fetched object's quality and origin from the
// object itself, not from anything the model said — then computes each
// assertion's status class-relative to that evidence and the assertion's
// security as the join of what backs it. A model that claims "established" over
// a general-web page is overruled here.
//
// Both resolve the task to its (org, mode, mandate) through the same store the
// rest of the runtime loads from, so a run only ever reads and writes its own
// mandate's records.
type Epistemics struct {
	db       *storage.Store
	excerpts epistemic.Excerpter
	writer   *epistemic.Writer
	now      func() time.Time
}

var (
	_ agent.EpistemicReader = (*Epistemics)(nil)
	_ agent.EpistemicWriter = (*Epistemics)(nil)
)

// NewEpistemics binds the reader/writer ports to a storage.Store. excerpts is
// the artifact store the writer reads spans and classification text from; it may
// be nil when no artifact store is configured, in which case a cited span
// carries no excerpt and an object is classified on its metadata alone. The
// clock stamps created_at on a record that carries none; it is injected so a
// test can make the timestamps deterministic.
func NewEpistemics(db *storage.Store, excerpts epistemic.Excerpter, now func() time.Time) *Epistemics {
	if now == nil {
		now = time.Now
	}
	return &Epistemics{db: db, excerpts: excerpts, writer: epistemic.NewWriter(db, excerpts), now: now}
}

// LoadWorkingSet implements agent.EpistemicReader.
func (e *Epistemics) LoadWorkingSet(ctx context.Context, taskID string) (agent.EpistemicWorkingSet, agent.EpistemicStaging, error) {
	tm, err := e.db.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return agent.EpistemicWorkingSet{}, agent.EpistemicStaging{}, err
	}

	const limit = agent.MaxWorkingSetRecords
	issues, err := e.db.ListTaskIssues(ctx, taskID, tm.OrgID, tm.Mode, limit)
	if err != nil {
		return agent.EpistemicWorkingSet{}, agent.EpistemicStaging{}, err
	}
	assertions, err := e.db.ListTaskAssertions(ctx, taskID, tm.OrgID, tm.Mode, limit)
	if err != nil {
		return agent.EpistemicWorkingSet{}, agent.EpistemicStaging{}, err
	}
	needs, err := e.db.ListTaskInformationNeeds(ctx, taskID, tm.OrgID, tm.Mode, limit)
	if err != nil {
		return agent.EpistemicWorkingSet{}, agent.EpistemicStaging{}, err
	}

	staging := agent.EpistemicStaging{Issues: issues, Assertions: assertions, Needs: needs}
	return workingSetOf(issues, assertions, needs), staging, nil
}

// Apply implements agent.EpistemicWriter. It writes a wake's staged records in a
// stable order: issues first (an assertion or need may reference one), then
// needs, then the evidence spans (resolved to rows with runtime-computed
// quality), and finally the assertions — each with its status computed from the
// resolved evidence and its security joined from the same. It then returns the
// working set reflecting the commit.
func (e *Epistemics) Apply(ctx context.Context, taskID string, staging agent.EpistemicStaging) (agent.EpistemicWorkingSet, error) {
	tm, err := e.db.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return agent.EpistemicWorkingSet{}, err
	}
	scope := artifact.Scope{OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID}

	for _, iss := range staging.Issues {
		if err := e.db.UpsertIssue(ctx, tm.OrgID, tm.Mode, tm.MandateID, taskID, iss, e.stamp(iss.CreatedAt)); err != nil {
			return agent.EpistemicWorkingSet{}, fmt.Errorf("runtimeadapt: apply issue %s: %w", iss.ID, err)
		}
	}
	for _, need := range staging.Needs {
		if err := e.db.UpsertInformationNeed(ctx, tm.OrgID, tm.Mode, tm.MandateID, taskID, need, e.now()); err != nil {
			return agent.EpistemicWorkingSet{}, fmt.Errorf("runtimeadapt: apply information need %s: %w", need.ID, err)
		}
	}

	// Resolve every staged span to an evidence row, classifying the fetched
	// object's quality and origin from the object itself. The returned refs are
	// what the assertion status is then computed against.
	refs, err := e.citeSpans(ctx, scope, taskID, staging.Evidence)
	if err != nil {
		return agent.EpistemicWorkingSet{}, err
	}

	for _, a := range staging.Assertions {
		supports := e.refsFor(ctx, scope, a.Supports, refs)
		contradicts := e.refsFor(ctx, scope, a.Contradicts, refs)
		// The model proposed the links; the runtime disposes the status and the
		// security label. Neither is ever taken from what the model set.
		a.Status = agent.ComputeStatus(a.Class, supports, contradicts)
		a.Security = joinSecurity(supports)
		if a.CreatedAt.IsZero() {
			a.CreatedAt = e.now()
		}
		if err := e.db.UpsertAssertion(ctx, tm.OrgID, tm.Mode, tm.MandateID, taskID, a); err != nil {
			return agent.EpistemicWorkingSet{}, fmt.Errorf("runtimeadapt: apply assertion %s: %w", a.ID, err)
		}
	}

	return workingSetOf(staging.Issues, staging.Assertions, staging.Needs), nil
}

// citeSpans resolves each staged span to an evidence row and returns the refs
// keyed by evidence id. The quality is computed by Classify over the fetched
// object and the instance's authenticity floor; the origin group is derived so
// corroboration counts distinct origins, not copies. Cite itself validates the
// locator against the stored artifact and reads the stored excerpt, so the
// resolver's proposed excerpt is never trusted as the row's content.
func (e *Epistemics) citeSpans(ctx context.Context, scope artifact.Scope, taskID string, spans []shadway.EvidenceRef) (map[string]shadway.EvidenceRef, error) {
	refs := make(map[string]shadway.EvidenceRef, len(spans))
	instances, err := e.instanceIndex(ctx, scope)
	if err != nil {
		return nil, err
	}
	for _, span := range spans {
		a, err := e.db.GetArtifactInMandate(ctx, span.ArtifactID, scope.OrgID, scope.Mode, scope.MandateID)
		if err != nil {
			return nil, fmt.Errorf("runtimeadapt: cite span %s: %w", span.ID, err)
		}
		obj := epistemic.Object{
			Kind:      a.Kind,
			MediaType: a.MediaType,
			Filename:  a.Filename,
			URI:       a.Source.URI,
			Text:      e.classifyText(ctx, scope, span.ArtifactID),
			CreatedBy: "resolver",
		}
		hints := hintsFor(instances, a.Source.SourceInstanceID)
		quality := epistemic.Classify(obj, hints)
		ref, err := e.writer.Cite(ctx, epistemic.Span{
			ID:             span.ID,
			Scope:          scope,
			TaskID:         taskID,
			Locator:        span.Locator,
			Quality:        quality,
			CreatedBy:      "resolver",
			OperationID:    span.ID,
			CounterpartyID: span.CounterpartyID,
			OriginGroup:    epistemic.OriginGroup(obj, a.SHA256, span.CounterpartyID, a.Source.ExternalID),
		})
		if err != nil {
			return nil, fmt.Errorf("runtimeadapt: cite span %s: %w", span.ID, err)
		}
		refs[span.ID] = ref
	}
	return refs, nil
}

// classifyText reads the leading text of an artifact to feed Classify's content
// signals. It reads the whole document bounded to classifyTextBytes; a locator
// the store cannot resolve yields empty text, and Classify falls back to the
// object's metadata. A read error is not fatal here: it only weakens the
// classification, never blocks the commit.
func (e *Epistemics) classifyText(ctx context.Context, scope artifact.Scope, artifactID string) string {
	if e.excerpts == nil {
		return ""
	}
	text, err := e.excerpts.Excerpt(ctx, scope, artifact.Locator{ArtifactID: artifactID, WholeDocument: true}, classifyTextBytes)
	if err != nil {
		return ""
	}
	return text
}

// refsFor resolves a list of evidence ids to refs: those cited this wake come
// from refs, and any referencing evidence from an earlier wake is loaded from
// the store. An id that resolves to neither is dropped, so a stale link cannot
// silently inflate a status.
func (e *Epistemics) refsFor(ctx context.Context, scope artifact.Scope, ids []string, refs map[string]shadway.EvidenceRef) []shadway.EvidenceRef {
	out := make([]shadway.EvidenceRef, 0, len(ids))
	for _, id := range ids {
		if ref, ok := refs[id]; ok {
			out = append(out, ref)
			continue
		}
		ev, err := e.db.GetEvidence(ctx, id, scope.OrgID, scope.Mode)
		if err != nil {
			continue
		}
		out = append(out, shadway.EvidenceRef{
			ID: ev.ID, ArtifactID: ev.ArtifactID, Locator: ev.Locator, Quality: ev.Quality,
			Security: artifact.SourceSecurity{Classification: ev.Classification},
			Excerpt:  ev.Excerpt, CounterpartyID: ev.CounterpartyID, OriginGroup: ev.OriginGroup,
		})
	}
	return out
}

// instanceIndex loads the org's source instances once and indexes them by id so
// a span's artifact can be matched to the instance that produced it.
func (e *Epistemics) instanceIndex(ctx context.Context, scope artifact.Scope) (map[string]storage.SourceInstance, error) {
	list, err := e.db.ListSourceInstances(ctx, scope.OrgID, scope.Mode)
	if err != nil {
		return nil, fmt.Errorf("runtimeadapt: list source instances: %w", err)
	}
	index := make(map[string]storage.SourceInstance, len(list))
	for _, si := range list {
		index[si.Instance.ID] = si
	}
	return index, nil
}

// hintsFor builds the classification hints for the instance an artifact came
// from. An artifact whose instance is not in the catalog (a builtin id not yet
// provisioned, say) gets empty hints, so Classify falls back to the object's own
// kind and content rather than assigning an authority the instance never
// vouched for.
func hintsFor(instances map[string]storage.SourceInstance, instanceID string) epistemic.SourceHints {
	si, ok := instances[instanceID]
	if !ok {
		return epistemic.SourceHints{}
	}
	d := si.Instance.Descriptor
	return epistemic.SourceHints{
		InstanceKind:      string(si.Instance.Kind),
		AuthenticityFloor: d.AuthenticityFloor,
		PossibleClasses:   d.PossibleSourceClasses,
	}
}

// joinSecurity computes an assertion's security label as the join of its
// supports' labels: the most restrictive confidentiality wins and restricted
// reader sets intersect, so an assertion is at least as protected as the
// strictest evidence behind it. An assertion with no supports gets the
// fail-closed zero label (private, untrusted).
func joinSecurity(supports []shadway.EvidenceRef) shadway.SecurityLabel {
	var label shadway.SecurityLabel
	for i, ref := range supports {
		l := labelForClassification(ref.Security.Classification, ref.Security.Audience)
		if i == 0 {
			label = l
			continue
		}
		label = label.Join(l)
	}
	return label.Normalized()
}

// labelForClassification maps a source object's four-level classification onto
// the runtime's three-level confidentiality. internal and confidential both
// stay private (never externally shareable, no explicit reader allowlist);
// restricted carries its audience as the reader set. Integrity is untrusted:
// resolved evidence is external source content, and only a later declassifier
// may raise it.
func labelForClassification(c artifact.Classification, audience []string) shadway.SecurityLabel {
	label := shadway.SecurityLabel{Integrity: shadway.IntegrityUntrusted}
	switch c {
	case artifact.ClassificationPublic:
		label.Confidentiality = shadway.ConfidentialityPublic
	case artifact.ClassificationRestricted:
		label.Confidentiality = shadway.ConfidentialityRestricted
		label.Readers = audience
	default:
		label.Confidentiality = shadway.ConfidentialityPrivate
	}
	return label.Normalized()
}

func (e *Epistemics) stamp(at time.Time) time.Time {
	if at.IsZero() {
		return e.now()
	}
	return at
}

// workingSetOf derives the bounded working set from the loaded records: the
// issue and assertion ids still in play, and the needs still worth attempting.
func workingSetOf(issues []agent.Issue, assertions []agent.Assertion, needs []agent.InformationNeed) agent.EpistemicWorkingSet {
	var ws agent.EpistemicWorkingSet
	for _, iss := range issues {
		if iss.State == agent.IssueResolved || iss.State == agent.IssueMoot {
			continue
		}
		ws.ActiveIssueIDs = append(ws.ActiveIssueIDs, iss.ID)
	}
	for _, a := range assertions {
		ws.ActiveAssertionIDs = append(ws.ActiveAssertionIDs, a.ID)
	}
	for _, n := range needs {
		// An open need is still to attempt; one deferred this wake is retriable
		// on a later wake. A satisfied or permanently unsatisfiable need is done.
		if n.Status == agent.NeedOpen || n.Status == agent.NeedUnsatisfiableThisWake {
			ws.OpenNeedIDs = append(ws.OpenNeedIDs, n.ID)
		}
	}
	return ws
}
