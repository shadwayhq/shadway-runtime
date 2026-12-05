package openrouter

import (
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver/openaichat"
)

// vendor names this driver in every classified error it returns.
const vendor = "openrouter"

// classify maps the router's error vocabulary onto the port's classes. The
// canonical error_type (carried in error.metadata) is authoritative when
// present — it survives the router collapsing several failures onto one HTTP
// status; the status is the fallback.
func classify(status int, errorType string) modeldriver.ErrorClass {
	switch errorType {
	case "authentication":
		return modeldriver.ClassAuth
	case "permission_denied":
		return modeldriver.ClassPermission
	case "payment_required":
		return modeldriver.ClassBilling
	case "rate_limit_exceeded":
		return modeldriver.ClassRateLimited
	case "provider_overloaded", "provider_unavailable", "timeout", "server":
		return modeldriver.ClassTransient
	case "context_length_exceeded", "invalid_request", "invalid_prompt", "content_policy_violation":
		return modeldriver.ClassInvalidRequest
	case "model_not_found", "no_providers":
		return modeldriver.ClassModelUnavailable
	}
	return openaichat.ClassifyStatus(status)
}
