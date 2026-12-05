package browserbind

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// browserSegment is one continuous vendor session: billable browser time.
type browserSegment struct {
	key       string
	orgID     string
	mode      string
	mandateID string
	runID     string
	start     time.Time
	end       time.Time
}

type usageRecorder interface {
	RecordUsage(context.Context, storage.UsageRecord) error
}

// recordBrowserTime meters a session segment in milliseconds. Failures are
// logged, not returned: a run must still settle and wake its parent, and the
// missing usage is visible as unknown provider cost for reconciliation.
func recordBrowserTime(ctx context.Context, store usageRecorder, logger *slog.Logger, seg browserSegment) {
	ms := seg.end.Sub(seg.start).Milliseconds()
	if ms <= 0 {
		return
	}
	start := seg.start.UTC()
	err := store.RecordUsage(ctx, storage.UsageRecord{
		MeasurementID: seg.key + ":browser:" + strconv.FormatInt(start.UnixNano(), 10),
		OperationID:   seg.key,
		OrgID:         seg.orgID,
		Mode:          seg.mode,
		MandateID:     seg.mandateID,
		Capability:    "browser.run",
		ActionClass:   "session",
		Meter:         "browser_active_milliseconds",
		Unit:          "millisecond",
		Units:         ms,
		IntervalStart: &start,
		At:            seg.end.UTC(),
	})
	// A segment metered once already (parked, then settled while waiting)
	// keeps its first measurement.
	if err != nil && !errors.Is(err, storage.ErrUsageConflict) {
		logger.Warn("browserbind: record browser time", "run", seg.runID, "error", err)
	}
}
