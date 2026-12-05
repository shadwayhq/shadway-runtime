package artifactstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// Ingestor is the surface executors and recorders use to store the pending
// artifacts a result or event carries. *Store implements it; a nil Ingestor
// means no object store is configured.
type Ingestor interface {
	Ingest(ctx context.Context, c artifact.Create, p artifact.Pending) (Ingested, error)
	Relate(ctx context.Context, scope artifact.Scope, rel artifact.Relation) error
}

// IngestArtifact is Ingest without the text status, in the shape the core
// retriever's ArtifactSink port asks for.
func (s *Store) IngestArtifact(ctx context.Context, c artifact.Create, p artifact.Pending) (artifact.Artifact, error) {
	ing, err := s.Ingest(ctx, c, p)
	if err != nil {
		return artifact.Artifact{}, err
	}
	return ing.Artifact, nil
}

// HandleView is the handle plus what ingestion learned about its text. It is
// what replaces a pending artifact in a result's Output or an event's Payload.
type HandleView struct {
	artifact.Handle
	TextStatus TextStatus `json:"text_status"`
}

// Map renders the handle as the plain map a Result.Output or event Payload
// holds.
func (h HandleView) Map() map[string]any {
	return map[string]any{
		"artifact_id": h.ArtifactID,
		"filename":    h.Filename,
		"media_type":  h.MediaType,
		"size_bytes":  h.SizeBytes,
		"sha256":      h.SHA256,
		"text_status": string(h.TextStatus),
	}
}

// HandleMaps renders a slice of handles for Output or Payload.
func HandleMaps(hs []HandleView) []map[string]any {
	out := make([]map[string]any, len(hs))
	for i, h := range hs {
		out[i] = h.Map()
	}
	return out
}

// IngestAll stores every pending artifact under deterministic ids derived
// from operationID and the pending's index, then writes the relations the
// producer declared. A relation may name a sibling pending as "#<index>";
// the placeholder is replaced with that sibling's stored id. The returned
// handles are in the same order as the input.
//
// IngestAll is idempotent under operationID: a replay derives the same ids
// and Ingest returns the rows already written.
func IngestAll(ctx context.Context, ing Ingestor, scope artifact.Scope, taskID, operationID string, pendings []artifact.Pending) ([]HandleView, error) {
	if len(pendings) == 0 {
		return nil, nil
	}
	if ing == nil {
		return nil, artifact.ErrUnavailable
	}
	handles := make([]HandleView, len(pendings))
	storedIDs := make([]string, len(pendings))
	for i, p := range pendings {
		got, err := ing.Ingest(ctx, artifact.Create{
			ID: ids.Derived("art", operationID, i), Scope: scope, TaskID: taskID, OperationID: operationID,
		}, p)
		if err != nil {
			return nil, fmt.Errorf("ingest artifact %d of %s: %w", i, operationID, err)
		}
		storedIDs[i] = got.Artifact.ID
		handles[i] = HandleView{Handle: artifact.HandleOf(got.Artifact), TextStatus: got.TextStatus}
	}
	for i, p := range pendings {
		for _, rel := range p.Relations {
			from, err := resolvePlaceholder(rel.FromID, storedIDs)
			if err != nil {
				return nil, err
			}
			to, err := resolvePlaceholder(rel.ToID, storedIDs)
			if err != nil {
				return nil, err
			}
			if from == "" {
				from = storedIDs[i]
			}
			if err := ing.Relate(ctx, scope, artifact.Relation{FromID: from, ToID: to, Kind: rel.Kind}); err != nil {
				return nil, fmt.Errorf("relate artifact %d of %s: %w", i, operationID, err)
			}
		}
	}
	return handles, nil
}

// resolvePlaceholder maps "#<index>" to the stored id at that index and
// returns any other id unchanged.
func resolvePlaceholder(id string, storedIDs []string) (string, error) {
	rest, ok := strings.CutPrefix(id, "#")
	if !ok {
		return id, nil
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 || n >= len(storedIDs) {
		return "", errors.New("artifact relation names a pending index that does not exist: " + id)
	}
	return storedIDs[n], nil
}
