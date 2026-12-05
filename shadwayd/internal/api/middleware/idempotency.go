package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// errNoPrincipal marks the wiring bug of idempotency running before auth. It can
// only fire if the middleware chain is assembled in the wrong order.
var errNoPrincipal = errors.New("idempotency: no authenticated principal in context")

// maxIdempotentBodyBytes caps the request body we will buffer to fingerprint.
// These are small JSON mutations; a body larger than this is not a real request,
// and buffering it unbounded would be a memory-exhaustion lever.
const maxIdempotentBodyBytes = 1 << 20 // 1 MiB
const defaultMaxIdempotentUploadBytes int64 = 100 << 20

const encryptedResponseVersion byte = 1

// IdempotencyStore is the slice of storage the idempotency middleware needs.
// Kept narrow so the link can be tested without a database.
type IdempotencyStore interface {
	ClaimIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string, fingerprint []byte, requestID string) error
	GetIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string) (storage.IdempotencyRecord, error)
	CompleteIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string, status int32, headers, body []byte) error
	ReleaseIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string) error
	TakeOverStaleLock(ctx context.Context, orgID, mode, apiVersion, key string, fingerprint []byte, requestID string, cutoff time.Time) (bool, error)
}

// Idempotency makes a mutation safe to retry. A caller sends the same
// Idempotency-Key on a retry; the first request with a key does the work and its
// response is remembered, and any later request with that key replays the stored
// response instead of doing the work again.
//
// The rules, following Stripe's design:
//   - Only mutations are covered. A GET has no side effect to guard, so it runs
//     straight through, and a request without a key does too.
//   - The first request wins a lock (the primary-key insert is the lock, so
//     exactly one concurrent caller wins), runs, and stores its response.
//   - A retry with the same key and the same request replays that response.
//   - A retry with the same key but a *different* request is rejected: the key
//     stands for one specific mutation, and reusing it for another is a caller
//     bug we must surface, not silently run.
//   - A retry that arrives while the first request is still running is told to
//     try again shortly, rather than racing it.
//   - If the first request crashed mid-flight and left its lock held, a later
//     retry takes the abandoned lock over once it is old enough and runs.
//
// A server failure (5xx) is deliberately *not* stored: it is not a definitive
// outcome, so the lock is released and the caller may retry the same key and
// actually get the work done. That is safe here because duplicate side effects
// are prevented one layer down, at the effect, by a stable operation id — the
// HTTP key guards against duplicate requests, not duplicate effects.
func Idempotency(store IdempotencyStore, cipher *secrets.Cipher, clock shadway.Clock, staleAfter time.Duration, uploadLimits ...int64) Middleware {
	uploadLimit := defaultMaxIdempotentUploadBytes
	if len(uploadLimits) > 0 && uploadLimits[0] > 0 {
		uploadLimit = uploadLimits[0]
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isMutation(r.Method) {
				next.ServeHTTP(w, r)
				return
			}
			// Billing keeps its own durable idempotency for plan changes and
			// top-ups, and hosted-session URLs are secrets that must not be
			// replayed from a response cache.
			if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/billing/") {
				next.ServeHTTP(w, r)
				return
			}
			if cipher == nil {
				apierror.Write(w, r, apierror.Internal(errors.New("idempotency: response cipher is required")))
				return
			}
			key := r.Header.Get("Idempotency-Key")
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}
			principal, ok := reqctx.PrincipalFrom(r.Context())
			if !ok {
				// Auth runs before this link, so a missing principal is a wiring
				// bug, not a caller condition. Fail closed rather than treat an
				// unauthenticated request as idempotent.
				apierror.Write(w, r, apierror.Internal(errNoPrincipal))
				return
			}

			humanScoped := false
			switch {
			case r.URL.Path == "/v1/model_connections" || strings.HasPrefix(r.URL.Path, "/v1/model_connections/") || r.URL.Path == "/v1/model_policy":
				humanScoped = true
				if principal.HumanUserID == "" || !principal.BillingAdmin {
					apierror.Write(w, r, apierror.New(apierror.CodeAuthorityLimitExceeded, "A human billing administrator is required."))
					return
				}
			case r.URL.Path == "/v1/connections" || strings.HasPrefix(r.URL.Path, "/v1/connections/") || strings.HasPrefix(r.URL.Path, "/v1/connectors/"):
				// Starting a connection returns a single-use sign-in link bound
				// to the person who asked; a replay must never hand it to
				// someone else in the workspace.
				humanScoped = true
			case r.URL.Path == "/v1/notification_preferences" || strings.HasPrefix(r.URL.Path, "/v1/notification_preferences/"):
				// A cached response carries one person's email address, so a
				// replay must never cross to another person in the workspace.
				humanScoped = true
				if principal.HumanUserID == "" {
					apierror.Write(w, r, apierror.New(apierror.CodeAuthorityLimitExceeded, "A signed-in person is required."))
					return
				}
			case r.URL.Path == "/v1/verified_recipients" || strings.HasPrefix(r.URL.Path, "/v1/verified_recipients/"):
				humanScoped = true
				if principal.HumanUserID == "" || !principal.RecipientAdmin {
					apierror.Write(w, r, apierror.New(apierror.CodeAuthorityLimitExceeded, "A human recipient administrator is required."))
					return
				}
			}

			var body []byte
			if isMultipart(r.Header.Get("Content-Type")) {
				var cleanup func()
				var tooLarge bool
				var err error
				body, cleanup, tooLarge, err = spoolMultipartFingerprint(r, uploadLimit+maxIdempotentBodyBytes)
				if cleanup != nil {
					defer cleanup()
				}
				if err != nil {
					apierror.WriteRequestError(w, r, err)
					return
				}
				if tooLarge {
					apierror.Write(w, r, apierror.New(apierror.CodeInvalidRequest, "Request body is too large."))
					return
				}
			} else {
				var tooLarge bool
				var err error
				body, tooLarge, err = readBody(r)
				if err != nil {
					apierror.WriteRequestError(w, r, err)
					return
				}
				if tooLarge {
					apierror.Write(w, r, apierror.New(apierror.CodeInvalidRequest, "Request body is too large."))
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			fingerprint := fingerprintRequest(r.Method, r.URL.Path, body)
			if humanScoped {
				h := sha256.New()
				h.Write(fingerprint)
				h.Write([]byte(principal.HumanUserID))
				fingerprint = h.Sum(nil)
			}
			requestID := reqctx.RequestID(r.Context())
			orgID := principal.OrgID
			mode := principal.Mode
			apiVersion := reqctx.APIVersion(r.Context())
			if apiVersion == "" {
				apierror.Write(w, r, apierror.Internal(errors.New("idempotency: no API version in context")))
				return
			}

			if err := store.ClaimIdempotencyKey(r.Context(), orgID, mode, apiVersion, key, fingerprint, requestID); err != nil {
				apierror.Write(w, r, apierror.Internal(err))
				return
			}
			rec, err := store.GetIdempotencyKey(r.Context(), orgID, mode, apiVersion, key)
			if err != nil {
				apierror.Write(w, r, apierror.Internal(err))
				return
			}

			// We won the lock: this is the first request. Run it and store the
			// result under the key.
			if rec.RequestID == requestID {
				runAndStore(store, cipher, next, w, r, orgID, mode, apiVersion, key)
				return
			}

			// The key was already taken. Same key for a different request is a
			// caller mistake and must not silently run something new.
			if !bytes.Equal(rec.RequestFingerprint, fingerprint) {
				apierror.Write(w, r, apierror.New(apierror.CodeIdempotencyKeyReused,
					"This Idempotency-Key was already used for a different request."))
				return
			}

			// Same request, already finished: replay the stored response exactly.
			if rec.Completed() {
				if err := replay(w, rec, cipher); err != nil {
					apierror.Write(w, r, apierror.Internal(err))
				}
				return
			}

			// Same request, still locked: either the first request is genuinely
			// in flight, or its holder crashed and left the lock. If the lock is
			// old enough to be abandoned, take it over and run; otherwise tell the
			// caller to retry shortly.
			cutoff := clock.Now().Add(-staleAfter)
			if rec.LockedAt != nil && rec.LockedAt.Before(cutoff) {
				took, err := store.TakeOverStaleLock(r.Context(), orgID, mode, apiVersion, key, fingerprint, requestID, cutoff)
				if err != nil {
					apierror.Write(w, r, apierror.Internal(err))
					return
				}
				if took {
					runAndStore(store, cipher, next, w, r, orgID, mode, apiVersion, key)
					return
				}
			}
			apierror.Write(w, r, apierror.New(apierror.CodeRequestInFlight,
				"A previous request with this Idempotency-Key is still being processed. Retry shortly."))
		})
	}
}

func isMultipart(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "multipart/form-data"
}

// spoolMultipartFingerprint keeps large uploads off the heap while deriving a
// boundary-independent fingerprint. Each part is represented by its semantic
// metadata and content digest, then sorted so harmless multipart ordering and a
// newly generated boundary do not turn a retry into a false key conflict.
func spoolMultipartFingerprint(r *http.Request, maxBytes int64) ([]byte, func(), bool, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		return nil, nil, false, errors.New("idempotency: malformed multipart content type")
	}
	f, err := os.CreateTemp("", "shadway-idempotency-upload-*")
	if err != nil {
		return nil, nil, false, fmt.Errorf("idempotency: create upload spool: %w", err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}
	if r.Body != nil {
		defer r.Body.Close()
	}
	n, err := io.Copy(f, io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		cleanup()
		return nil, nil, false, fmt.Errorf("idempotency: spool upload: %w", err)
	}
	if n > maxBytes {
		cleanup()
		return nil, nil, true, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, false, err
	}
	mr := multipart.NewReader(f, params["boundary"])
	var parts [][]byte
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanup()
			return nil, nil, false, fmt.Errorf("idempotency: parse multipart upload: %w", err)
		}
		h := sha256.New()
		_, _ = io.WriteString(h, part.FormName()+"\x00"+part.FileName()+"\x00"+strings.ToLower(part.Header.Get("Content-Type"))+"\x00")
		if _, err := io.Copy(h, part); err != nil {
			part.Close()
			cleanup()
			return nil, nil, false, err
		}
		part.Close()
		parts = append(parts, h.Sum(nil))
	}
	sort.Slice(parts, func(i, j int) bool { return bytes.Compare(parts[i], parts[j]) < 0 })
	h := sha256.New()
	for _, part := range parts {
		h.Write(part)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, false, err
	}
	r.Body = f
	return h.Sum(nil), cleanup, false, nil
}

// runAndStore runs the handler against a buffer, then either stores the response
// and sends it, or — on a server failure — releases the lock so the caller can
// retry the same key. The handler's output is buffered rather than streamed so
// it is recorded before the caller ever sees it: if we crash after storing but
// before sending, the retry replays; there is no window where the caller got a
// result we did not remember.
//
// A panic in the handler is intentionally not caught here. It unwinds past this
// point with the lock still held and nothing sent, so the outer recovery link
// returns the 500 and a later retry finds the abandoned lock and takes it over —
// exactly the crash path.
func runAndStore(store IdempotencyStore, cipher *secrets.Cipher, next http.Handler, w http.ResponseWriter, r *http.Request, orgID, mode, apiVersion, key string) {
	capture := &captureWriter{header: http.Header{}, status: http.StatusOK}
	next.ServeHTTP(capture, r)

	if capture.status >= 500 {
		if err := store.ReleaseIdempotencyKey(r.Context(), orgID, mode, apiVersion, key); err != nil {
			apierror.Write(w, r, apierror.Internal(err))
			return
		}
		writeCaptured(w, capture)
		return
	}

	headers, err := json.Marshal(capture.header)
	if err != nil {
		apierror.Write(w, r, apierror.Internal(err))
		return
	}
	body, err := cipher.Seal(capture.body.Bytes())
	if err != nil {
		apierror.Write(w, r, apierror.Internal(fmt.Errorf("idempotency: encrypt response: %w", err)))
		return
	}
	body = append([]byte{encryptedResponseVersion}, body...)
	if err := store.CompleteIdempotencyKey(r.Context(), orgID, mode, apiVersion, key, int32(capture.status), headers, body); err != nil {
		apierror.Write(w, r, apierror.Internal(err))
		return
	}
	writeCaptured(w, capture)
}

// replay writes a previously stored response back to the caller, marked so the
// caller can tell a replay from a fresh result.
func replay(w http.ResponseWriter, rec storage.IdempotencyRecord, cipher *secrets.Cipher) error {
	if len(rec.ResponseBody) == 0 || rec.ResponseBody[0] != encryptedResponseVersion {
		return errors.New("idempotency: stored response is not encrypted")
	}
	body, err := cipher.Open(rec.ResponseBody[1:])
	if err != nil {
		return fmt.Errorf("idempotency: decrypt stored response: %w", err)
	}
	var headers http.Header
	if len(rec.ResponseHeaders) > 0 {
		_ = json.Unmarshal(rec.ResponseHeaders, &headers)
	}
	for k, vs := range headers {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Idempotent-Replayed", "true")
	status := http.StatusOK
	if rec.ResponseStatus != nil {
		status = int(*rec.ResponseStatus)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return nil
}

func writeCaptured(w http.ResponseWriter, c *captureWriter) {
	for k, vs := range c.header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(c.status)
	_, _ = w.Write(c.body.Bytes())
}

// captureWriter buffers a handler's response instead of sending it, so the
// response can be stored before the caller sees it.
type captureWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
	wrote  bool
}

func (c *captureWriter) Header() http.Header { return c.header }

func (c *captureWriter) WriteHeader(status int) {
	if c.wrote {
		return
	}
	c.status = status
	c.wrote = true
}

func (c *captureWriter) Write(b []byte) (int, error) {
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	return c.body.Write(b)
}

func isMutation(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

// fingerprintRequest is the canonical hash of a request used to tell "the same
// request again" from "a different request reusing the key". Method, path, and
// body together define the mutation; the newlines keep fields from running into
// one another.
func fingerprintRequest(method, path string, body []byte) []byte {
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte("\n"))
	h.Write([]byte(path))
	h.Write([]byte("\n"))
	h.Write(body)
	return h.Sum(nil)
}

// readBody reads the request body up to the cap. tooLarge is true if the body
// exceeds it, in which case body is not usable.
func readBody(r *http.Request) (body []byte, tooLarge bool, err error) {
	if r.Body == nil {
		return nil, false, nil
	}
	limited := io.LimitReader(r.Body, maxIdempotentBodyBytes+1)
	buf, err := io.ReadAll(limited)
	if err != nil {
		return nil, false, err
	}
	if len(buf) > maxIdempotentBodyBytes {
		return nil, true, nil
	}
	return buf, false, nil
}
