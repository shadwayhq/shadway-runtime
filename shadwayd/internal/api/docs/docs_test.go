package docs

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestHandlerServesReferenceAndSpec(t *testing.T) {
	h := Handler("/docs")

	cases := []struct {
		name        string
		path        string
		wantType    string
		wantContain string
	}{
		{"reference page", "/docs", "text/html; charset=utf-8", "createApiReference"},
		{"contract", "/openapi.yaml", "application/yaml", "openapi:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantType {
				t.Errorf("content-type = %q, want %q", got, tc.wantType)
			}
			if body := rec.Body.String(); !strings.Contains(body, tc.wantContain) {
				t.Errorf("body missing %q", tc.wantContain)
			}
		})
	}
}

// TestEmbeddedSpecMatchesSource guards the build-time copy: if the canonical
// contract changes and nobody reran `make generate`, the embedded spec drifts
// and this fails. It is the unit-test twin of `make generate-check`.
func TestEmbeddedSpecMatchesSource(t *testing.T) {
	source, err := os.ReadFile("../../../../openapi/openapi.yaml")
	if err != nil {
		t.Fatalf("read canonical spec: %v", err)
	}
	if string(spec) != string(source) {
		t.Fatal("embedded openapi.yaml differs from openapi/openapi.yaml; run `go generate ./...`")
	}
}
