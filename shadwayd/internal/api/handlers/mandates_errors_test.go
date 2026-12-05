package handlers

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

func TestMandateCapabilityDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		err       error
		code      string
		status    int
		retryable bool
	}{
		{&service.CapabilityAvailabilityError{Name: "email", Reason: service.CapabilityProviderMissing}, "capability_provider_unavailable", 503, false},
		{&service.CapabilityAvailabilityError{Name: "email", Reason: service.CapabilityNotEnabled}, "capability_not_enabled", 403, false},
		{&service.CapabilityAvailabilityError{Name: "email", Reason: service.CapabilityCatalogMissing}, "capability_catalog_unavailable", 503, true},
		{&service.CapabilityAvailabilityError{Name: "email.send", Reason: service.CapabilityActionUnavailable}, "capability_unavailable", 422, false},
		{&service.CapabilityUnknownError{Name: "email.typo"}, "capability_unknown", 422, false},
		{&service.CapabilityNotGrantedError{Name: "phone"}, "invalid_parameter", 400, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/v1/mandates", nil)
			apierror.Write(rec, req, mandateError(tc.err))
			var env gen.ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || env.Error.Code != tc.code || env.Error.Retryable != tc.retryable || env.Error.Param == nil || *env.Error.Param != "authority.capabilities" {
				t.Fatalf("status=%d response=%s", rec.Code, rec.Body.String())
			}
		})
	}
}
