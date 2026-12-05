package execution

import (
	"context"
	"errors"
	"log/slog"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Stable result codes for artifact storage failures. They replace the
// provider's result when its fetched objects could not be stored.
const (
	// CodeArtifactUnavailable: no object store is configured.
	CodeArtifactUnavailable = "artifact_unavailable"
	// CodeArtifactTooLarge: a fetched object exceeds the configured ceiling.
	CodeArtifactTooLarge = "artifact_too_large"
	// CodeArtifactStoreFailed: the object store or database refused the write.
	CodeArtifactStoreFailed = "artifact_store_failed"
)

// OutputArtifactsKey is the Result.Output key under which stored artifact
// handles appear, in the same order as the provider's Result.Artifacts.
const OutputArtifactsKey = "artifacts"

// storeArtifacts stores every pending artifact on the result and replaces
// them with handles under Output["artifacts"]. On failure it returns a failed
// result with a stable code and no artifacts; the provider's effect is not
// undone, and the intent still resolves.
func (e *Executor) storeArtifacts(ctx context.Context, res shadway.Result, tm storage.TaskMandate, opID string) shadway.Result {
	scope := artifact.Scope{OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID}
	taskID, _ := taskIDFromOperationID(opID)
	handles, err := artifactstore.IngestAll(ctx, e.artifacts, scope, taskID, opID, res.Artifacts)
	res.Artifacts = nil
	if err != nil {
		e.log.Error("execution: store artifacts", slog.String("operation", opID), slog.Any("err", err))
		return shadway.Result{OK: false, Err: artifactErrorCode(err), CostNanoUSD: res.CostNanoUSD}
	}
	if res.Output == nil {
		res.Output = make(map[string]any, 1)
	}
	res.Output[OutputArtifactsKey] = artifactstore.HandleMaps(handles)
	if res.OutputLabels == nil {
		res.OutputLabels = make(map[string]shadway.SecurityLabel, 1)
	}
	// Handles are runtime-minted identifiers, not provider content: their
	// integrity is trusted. Confidentiality is left empty, which Normalized
	// resolves to private.
	res.OutputLabels[OutputArtifactsKey] = shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted}
	return res
}

func artifactErrorCode(err error) string {
	switch {
	case errors.Is(err, artifact.ErrUnavailable):
		return CodeArtifactUnavailable
	case errors.Is(err, artifact.ErrTooLarge):
		return CodeArtifactTooLarge
	default:
		return CodeArtifactStoreFailed
	}
}
