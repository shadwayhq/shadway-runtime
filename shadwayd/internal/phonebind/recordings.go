package phonebind

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// Recording copy tuning. A recording is ready at the vendor seconds after a call
// ends; the vendor keeps it for days, so a long backoff still lands it.
const (
	recordingInterval    = 15 * time.Second
	recordingLease       = 5 * time.Minute
	recordingBatch       = 8
	recordingMaxAttempts = 8
	recordingMaxBytes    = 512 << 20
	retentionBatch       = 50
	// A call's copy at the vendor is deleted this long after it ends, once it has
	// settled: long enough for consent carried by a late webhook to land, and for
	// a poll waiting on the summary to finish reading the call.
	vendorDeleteAfter = 30 * time.Minute
	vendorDeleteLease = 15 * time.Minute
	vendorDeleteBatch = 20
)

// RecordingKeeper copies each finished call's recording from the vendor into
// the object store, so the workspace's retention, not the vendor's, decides
// how long it lives, and deletes recordings and transcripts once they age out.
// It runs with the worker; Start launches the loop and Stop waits for it.
type RecordingKeeper struct {
	gate    *workgate.Gate
	store   *storage.Store
	objects objectstore.Store
	vendor  phone.CallRecords
	http    *http.Client
	clock   shadway.Clock
	log     *slog.Logger

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// NewRecordingKeeper builds the keeper. A nil objects store keeps nothing:
// recordings stay pending until a bucket is configured, and retention still
// deletes transcripts.
func NewRecordingKeeper(store *storage.Store, objects objectstore.Store, clock shadway.Clock, log *slog.Logger) *RecordingKeeper {
	return &RecordingKeeper{
		store: store, objects: objects, clock: clock, log: log,
		http: &http.Client{Timeout: 2 * time.Minute},
		stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// SetVendor gives the keeper the vendor's call records, so it deletes the vendor's
// copy of calls nobody agreed to record. Until it is set, the vendor's copy lives
// out the agent's retention.
func (k *RecordingKeeper) SetVendor(v phone.CallRecords) { k.vendor = v }

// Start launches the loop.
func (k *RecordingKeeper) Start() { go k.run() }

// Stop signals the loop and waits for it to exit. Safe to call more than once.
func (k *RecordingKeeper) Stop() {
	k.stopOnce.Do(func() { close(k.stop) })
	<-k.done
}

func (k *RecordingKeeper) run() {
	defer close(k.done)
	ticker := time.NewTicker(recordingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-k.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), recordingLease)
			k.Pass(ctx)
			cancel()
		}
	}
}

// Pass copies the recordings that are due and deletes expired call content.
// Each call's failure is its own: it is logged and retried, never stopping the
// pass.
func (k *RecordingKeeper) Pass(ctx context.Context) {
	if !k.gate.Open() {
		return
	}
	if k.objects != nil {
		now := k.clock.Now().UTC()
		calls, err := k.store.ClaimDueRecordings(ctx, now, now.Add(recordingLease), recordingBatch)
		if err != nil {
			k.log.ErrorContext(ctx, "phone: claim recordings", "err", err)
		}
		for _, call := range calls {
			k.copyOne(ctx, call)
		}
	}
	k.expire(ctx)
	k.deleteVendorCopies(ctx)
}

// deleteVendorCopies deletes the vendor's copy of each settled call that ended
// without agreement to record, or that carried a protected value. Shadway keeps
// nothing of those, and "not kept" has to hold at the vendor too. A failure is
// retried when its lease runs out.
func (k *RecordingKeeper) deleteVendorCopies(ctx context.Context) {
	if k.vendor == nil {
		return
	}
	now := k.clock.Now().UTC()
	calls, err := k.store.ClaimDueVendorDeletes(ctx, now, now.Add(-vendorDeleteAfter), now.Add(vendorDeleteLease), vendorDeleteBatch)
	if err != nil {
		k.log.ErrorContext(ctx, "phone: claim vendor deletes", "err", err)
		return
	}
	for _, call := range calls {
		if err := k.vendor.DeleteCall(ctx, call.ProviderCallID); err != nil {
			k.log.WarnContext(ctx, "phone: vendor delete will retry", "call", call.ID, "err", err)
			continue
		}
		if err := k.store.SetVendorDeleted(ctx, call, k.clock.Now().UTC()); err != nil {
			k.log.ErrorContext(ctx, "phone: record vendor delete", "call", call.ID, "err", err)
		}
	}
}

func (k *RecordingKeeper) copyOne(ctx context.Context, call storage.Call) {
	key, size, err := k.copy(ctx, call)
	if err == nil {
		if err := k.store.SetRecordingStored(ctx, call, key, size); err != nil {
			k.log.ErrorContext(ctx, "phone: record stored recording", "call", call.ID, "err", err)
		}
		return
	}
	// ClaimDueRecordings already counted this attempt.
	attempts := call.RecordingAttempts
	if attempts >= recordingMaxAttempts {
		k.log.WarnContext(ctx, "phone: giving up on a recording", "call", call.ID, "attempts", attempts, "err", err)
		if err := k.store.SetRecordingFailed(ctx, call); err != nil {
			k.log.ErrorContext(ctx, "phone: fail recording", "call", call.ID, "err", err)
		}
		return
	}
	backoff := min(30*time.Second<<attempts, 30*time.Minute)
	k.log.InfoContext(ctx, "phone: recording copy will retry", "call", call.ID, "in", backoff, "err", err)
	if err := k.store.SetRecordingRetry(ctx, call, k.clock.Now().UTC().Add(backoff)); err != nil {
		k.log.ErrorContext(ctx, "phone: schedule recording retry", "call", call.ID, "err", err)
	}
}

// copy streams the vendor's recording into the object store. The store needs
// the exact size up front, so a response without a length is spooled to a
// temporary file first.
func (k *RecordingKeeper) copy(ctx context.Context, call storage.Call) (string, int64, error) {
	src, err := url.Parse(call.RecordingSource)
	if err != nil || src.Scheme != "https" {
		return "", 0, fmt.Errorf("recording source is not an https URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.String(), nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("fetch recording: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("fetch recording: status %d", resp.StatusCode)
	}
	contentType := resp.Header.Get("Content-Type")
	key := recordingKey(call, contentType)
	body, size := io.Reader(resp.Body), resp.ContentLength
	if size < 0 || size > recordingMaxBytes {
		spool, n, err := spoolRecording(resp.Body)
		if err != nil {
			return "", 0, err
		}
		defer func() {
			spool.Close()
			os.Remove(spool.Name())
		}()
		body, size = spool, n
	}
	if err := k.objects.Put(ctx, key, body, size, recordingContentType(contentType)); err != nil {
		return "", 0, fmt.Errorf("store recording: %w", err)
	}
	return key, size, nil
}

// spoolRecording copies a body of unknown length to a temporary file, refusing
// one larger than any hour-long call could be.
func spoolRecording(r io.Reader) (*os.File, int64, error) {
	f, err := os.CreateTemp("", "shadway-recording-*")
	if err != nil {
		return nil, 0, fmt.Errorf("spool recording: %w", err)
	}
	n, err := io.Copy(f, io.LimitReader(r, recordingMaxBytes+1))
	if err == nil && n > recordingMaxBytes {
		err = errors.New("recording exceeds the size limit")
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, 0, fmt.Errorf("spool recording: %w", err)
	}
	return f, n, nil
}

// expire deletes recordings and transcripts past their retention. The object
// goes first: a failure after it leaves a row pointing at nothing, which the
// next pass finishes, rather than an object nothing points at.
func (k *RecordingKeeper) expire(ctx context.Context) {
	calls, err := k.store.ListExpiredCallContent(ctx, k.clock.Now().UTC(), retentionBatch)
	if err != nil {
		k.log.ErrorContext(ctx, "phone: list expired calls", "err", err)
		return
	}
	for _, call := range calls {
		if call.RecordingKey != "" && k.objects != nil {
			if err := k.objects.Delete(ctx, call.RecordingKey); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
				k.log.ErrorContext(ctx, "phone: delete expired recording", "call", call.ID, "err", err)
				continue
			}
		}
		if err := k.store.ForgetCallContent(ctx, call); err != nil {
			k.log.ErrorContext(ctx, "phone: forget expired call", "call", call.ID, "err", err)
		}
	}
}

// recordingKey names a call's recording in the bucket, partitioned by tenant.
func recordingKey(call storage.Call, contentType string) string {
	ext := ".wav"
	if exts, _ := mime.ExtensionsByType(recordingContentType(contentType)); len(exts) > 0 {
		ext = exts[0]
	}
	return "calls/" + call.OrgID + "/" + call.Mode + "/" + call.ID + ext
}

// recordingContentType keeps an audio type the vendor declared and otherwise
// assumes WAV, the vendor's recording format.
func recordingContentType(declared string) string {
	if t, _, err := mime.ParseMediaType(declared); err == nil && strings.HasPrefix(t, "audio/") {
		return t
	}
	return "audio/wav"
}

// UseGate stops the keeper claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (k *RecordingKeeper) UseGate(g *workgate.Gate) { k.gate = g }
