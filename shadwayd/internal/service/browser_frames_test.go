package service

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestReplayArchiveHoldsStepsAndFrames proves the zip carries the steps in
// order with the frames taken during each, every stored frame by its place in
// the visit, and leaves out a frame whose image retention already deleted.
func TestReplayArchiveHoldsStepsAndFrames(t *testing.T) {
	ctx := context.Background()
	bucket := memstore.New()
	for _, key := range []string{"k1", "k2"} {
		if err := bucket.Put(ctx, key, strings.NewReader("jpeg-"+key), 7, "image/jpeg"); err != nil {
			t.Fatal(err)
		}
	}
	taken := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	a := ReplayArchive{
		s:   &BrowserRuns{frames: bucket},
		run: storage.BrowserRun{ID: "brn_1", Objective: "Check  the\norder"},
		steps: []storage.BrowserVisitStep{
			{Seq: 1, Text: "Signing in", URL: "https://shop.example/signin", State: storage.VisitStepDone},
			{Seq: 2, Text: "Reading the order", State: storage.VisitStepDone},
		},
		frames: []storage.BrowserFrame{
			{Seq: 1, StepSeq: 1, ObjectKey: "k1", TakenAt: taken},
			{Seq: 2, StepSeq: 2, ObjectKey: "k2", TakenAt: taken},
			{Seq: 3, StepSeq: 2, ObjectKey: "gone", TakenAt: taken},
		},
	}
	var buf bytes.Buffer
	if err := a.Write(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]string, len(zr.File))
	var names []string
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(b)
		names = append(names, f.Name)
	}
	if got := strings.Join(names, ","); got != "steps.txt,frames/001.jpg,frames/002.jpg" {
		t.Fatalf("archive files = %s", got)
	}
	if files["frames/002.jpg"] != "jpeg-k2" {
		t.Fatalf("frame 2 = %q", files["frames/002.jpg"])
	}
	want := "Objective: Check the order\n\n" +
		"1. Signing in (done)\n   https://shop.example/signin\n   frames/001.jpg\n" +
		"2. Reading the order (done)\n   frames/002.jpg\n   frames/003.jpg\n"
	if files["steps.txt"] != want {
		t.Fatalf("steps.txt =\n%s\nwant\n%s", files["steps.txt"], want)
	}
	if a.Filename() != "brn_1-replay.zip" {
		t.Fatalf("filename = %s", a.Filename())
	}
}
