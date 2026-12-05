package google

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

func TestMapError(t *testing.T) {
	cases := []struct {
		body      string
		want      connectors.Code
		retryable bool
	}{
		{`{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded"}]}}`, connectors.CodeUnavailable, true},
		{`{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`, connectors.CodeNotFound, false},
		{`{"error":{"code":403,"status":"PERMISSION_DENIED"}}`, connectors.CodeRejected, false},
		{`{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`, connectors.CodeBadInput, false},
		{`{"error":{"code":409,"errors":[{"reason":"duplicate"}]}}`, connectors.CodeRejected, false},
	}
	for _, tc := range cases {
		got := MapError(0, nil, []byte(tc.body))
		if got == nil || got.Code != tc.want || got.Retryable != tc.retryable {
			t.Errorf("%s → %+v, want %s", tc.body, got, tc.want)
		}
	}
	if MapError(500, nil, []byte(`oops`)) != nil {
		t.Error("an unknown body falls back to the status mapping")
	}
}

func TestHostOverride(t *testing.T) {
	if (Options{}).Host(SheetsHost) != SheetsHost || (Options{APIBaseURL: "http://fake/"}).Host(GmailHost) != "http://fake" {
		t.Fatal("host override")
	}
}
