package browserbind

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type usageCapture struct {
	records []storage.UsageRecord
	err     error
}

func (u *usageCapture) RecordUsage(_ context.Context, r storage.UsageRecord) error {
	u.records = append(u.records, r)
	return u.err
}

func TestRecordBrowserTimeMetersEachSegmentOnce(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	capture := &usageCapture{}
	start := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	seg := browserSegment{key: "exec:1", orgID: "org", mode: "live", mandateID: "mnd", runID: "run", start: start, end: start.Add(90 * time.Second)}

	recordBrowserTime(context.Background(), capture, logger, seg)
	resumed := seg
	resumed.start, resumed.end = start.Add(10*time.Minute), start.Add(11*time.Minute)
	recordBrowserTime(context.Background(), capture, logger, resumed)

	if len(capture.records) != 2 {
		t.Fatalf("records=%+v", capture.records)
	}
	first := capture.records[0]
	if first.Meter != "browser_active_milliseconds" || first.Units != 90_000 || first.IntervalStart == nil || !first.IntervalStart.Equal(start) {
		t.Fatalf("first segment=%+v", first)
	}
	if first.MeasurementID == capture.records[1].MeasurementID {
		t.Fatal("two sessions of one run share a measurement identity")
	}

	recordBrowserTime(context.Background(), capture, logger, browserSegment{key: "exec:2", start: start, end: start})
	if len(capture.records) != 2 {
		t.Fatal("an empty segment was metered")
	}
}
