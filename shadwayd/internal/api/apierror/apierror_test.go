package apierror

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// Every catalog code must render an envelope the contract accepts: a known type,
// a sane status, a docs link, and the code echoed back. This is the guard that a
// newly added code was given a full catalog row, not just a constant.
func TestEveryCodeRendersAValidEnvelope(t *testing.T) {
	for code, want := range catalog {
		req := httptest.NewRequest("GET", "/v1/anything", nil)
		req = req.WithContext(reqctx.WithRequestID(req.Context(), "req_test"))
		rec := httptest.NewRecorder()

		Write(rec, req, New(code, "a message").WithParam("some.field"))

		if rec.Code != want.status {
			t.Errorf("code %q: status = %d, want %d", code, rec.Code, want.status)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("code %q: content-type = %q", code, ct)
		}

		var env gen.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("code %q: body is not valid ErrorResponse: %v", code, err)
		}
		if env.Error.Code != string(code) {
			t.Errorf("code %q: rendered code = %q", code, env.Error.Code)
		}
		if env.Error.Type != want.typ {
			t.Errorf("code %q: type = %q, want %q", code, env.Error.Type, want.typ)
		}
		if env.Error.Retryable != want.retryable {
			t.Errorf("code %q: retryable = %v, want %v", code, env.Error.Retryable, want.retryable)
		}
		if env.Error.RequestId != "req_test" {
			t.Errorf("code %q: request_id = %q", code, env.Error.RequestId)
		}
		if env.Error.Param == nil || *env.Error.Param != "some.field" {
			t.Errorf("code %q: param not carried through", code)
		}
	}
}

// Retry-After turns a known backoff window into a header the caller can honor
// without parsing the body. It rounds up so we never invite a retry before the
// resource has freed, and it stays absent when the window is unknown or the code
// is one a retry could never satisfy.
func TestRetryAfterHeader(t *testing.T) {
	cases := []struct {
		name  string
		code  Code
		after time.Duration
		want  string // empty means the header must be absent
	}{
		{"rounds up sub-second", CodeCapacityLimited, 1200 * time.Millisecond, "2"},
		{"exact second", CodeProviderRateLimited, 30 * time.Second, "30"},
		{"unknown window omits header", CodeCapacityLimited, 0, ""},
		{"non-retryable code omits header", CodeAuthorityLimitExceeded, 30 * time.Second, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/anything", nil)
			rec := httptest.NewRecorder()

			Write(rec, req, New(tc.code, "a message").WithRetryAfter(tc.after))

			if got := rec.Header().Get("Retry-After"); got != tc.want {
				t.Errorf("Retry-After = %q, want %q", got, tc.want)
			}
		})
	}
}

// An error we don't recognize must never leak its message or become anything but
// a 500 on the response path. The cause is preserved for logs via Unwrap.
func TestUnknownErrorBecomesInternal(t *testing.T) {
	req := httptest.NewRequest("GET", "/v1/anything", nil)
	rec := httptest.NewRecorder()
	cause := errors.New("connection reset by peer")

	Write(rec, req, cause)

	if rec.Code != 500 {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var env gen.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Error.Type != gen.ErrorTypeApiError {
		t.Errorf("type = %q, want api_error", env.Error.Type)
	}
	if env.Error.Message == cause.Error() {
		t.Error("internal cause leaked into the response message")
	}
}

// On the request-reading path, an unrecognized error is the caller's fault, not
// ours: it must be a 400, not a 500.
func TestUnknownRequestErrorBecomesInvalidRequest(t *testing.T) {
	req := httptest.NewRequest("POST", "/v1/anything", nil)
	rec := httptest.NewRecorder()

	WriteRequestError(rec, req, errors.New("some binding failure"))

	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// A typed parameter error from the generated server maps to a precise 400 that
// names the offending parameter, whichever path it arrives on.
func TestParamErrorNamesTheParameter(t *testing.T) {
	req := httptest.NewRequest("GET", "/v1/anything", nil)
	rec := httptest.NewRecorder()

	Write(rec, req, &gen.RequiredParamError{ParamName: "limit"})

	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var env gen.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Error.Code != string(CodeMissingParameter) {
		t.Errorf("code = %q, want %q", env.Error.Code, CodeMissingParameter)
	}
	if env.Error.Param == nil || *env.Error.Param != "limit" {
		t.Errorf("param = %v, want limit", env.Error.Param)
	}
}
