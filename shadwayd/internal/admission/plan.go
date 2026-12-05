package admission

import "errors"

// ErrPlanAdmissionUnavailable requires the edge to defer rather than bypass plan limits.
var ErrPlanAdmissionUnavailable = errors.New("plan admission unavailable")
