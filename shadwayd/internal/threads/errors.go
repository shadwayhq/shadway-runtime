package threads

import (
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// The service reports failures with these; WireError maps them to the API
// catalog at the edge. Their text is diagnostic, never a wire code.
var (
	ErrInvalidInput      = errors.New("threads: invalid input")
	ErrInvalidReply      = errors.New("threads: invalid model reply")
	ErrInvalidCapability = errors.New("threads: model selected an unavailable capability")
	ErrRevisionConflict  = errors.New("threads: revision conflict")
	ErrReplyInProgress   = errors.New("threads: reply in progress")
	ErrIdempotency       = errors.New("threads: client message id reused for another message")
	ErrNotReady          = errors.New("threads: draft not ready")
	ErrInvalidState      = errors.New("threads: thread cannot do that in its current state")
	ErrUnavailable       = errors.New("threads: chat is not configured on this deployment")
	ErrCommandRejected   = errors.New("threads: the job refused the command")
)

// BusyError is a reply refused for capacity before anything was saved. PerOrg
// separates one workspace's burst, which only it should back off from, from
// this process being full.
type BusyError struct {
	RetryAfter time.Duration
	PerOrg     bool
}

func (e *BusyError) Error() string {
	if e.PerOrg {
		return "threads: too many replies in progress for this workspace"
	}
	return "threads: too many replies in progress"
}

// WireError maps a thread failure to the API error catalog. It reports false
// for errors it does not own (a launch refused by the mandate service, say),
// which the caller maps with its own rules.
func WireError(err error) (*apierror.Error, bool) {
	var busy *BusyError
	if errors.As(err, &busy) {
		if busy.PerOrg {
			return apierror.New(apierror.CodeRateLimited, "Too many replies are running in this workspace. Retry shortly.").WithRetryAfter(busy.RetryAfter), true
		}
		return apierror.New(apierror.CodeCapacityLimited, "Shadway is busy. Retry shortly.").WithRetryAfter(busy.RetryAfter), true
	}
	switch {
	// First: a refusal wraps the mandate service's own error, which may be
	// a not-found that is not about the thread.
	case errors.Is(err, ErrCommandRejected):
		return apierror.New(apierror.CodeInvalidState, "The job refused this change. Nothing was applied."), true
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such thread."), true
	case errors.Is(err, storage.ErrProtectedContent):
		return apierror.New(apierror.CodeInvalidRequest,
			"The message looks like it holds protected data, such as a card number. Remove it and send again.").WithParam("message"), true
	case errors.Is(err, ErrInvalidInput):
		var input *inputError
		if errors.As(err, &input) {
			out := apierror.New(apierror.CodeInvalidRequest, input.message)
			if input.param != "" {
				out = out.WithParam(input.param)
			}
			return out, true
		}
		return apierror.New(apierror.CodeInvalidRequest, "The request is not valid."), true
	case errors.Is(err, ErrRevisionConflict):
		return apierror.New(apierror.CodeConflict, "The thread changed. Read it again and retry with its current revision.").WithParam("expected_revision"), true
	case errors.Is(err, ErrReplyInProgress):
		return apierror.New(apierror.CodeReplyInProgress, "Shadway is still replying in this thread. Send once the reply finishes."), true
	case errors.Is(err, ErrIdempotency):
		return apierror.New(apierror.CodeIdempotencyKeyReused, "This client_message_id was already used for a different message.").WithParam("client_message_id"), true
	case errors.Is(err, ErrNotReady):
		return apierror.New(apierror.CodeInvalidState, "It isn't ready yet. Answer Shadway's open questions first."), true
	case errors.Is(err, ErrInvalidState):
		return apierror.New(apierror.CodeInvalidState, "The thread cannot do that right now."), true
	case errors.Is(err, ErrUnavailable):
		return apierror.New(apierror.CodeCapabilityProviderUnavailable, "Chat is not configured on this deployment."), true
	}
	return nil, false
}

// inputError is ErrInvalidInput with the caller-facing reason and field.
type inputError struct {
	param   string
	message string
}

func (e *inputError) Error() string { return "threads: invalid input: " + e.message }
func (e *inputError) Unwrap() error { return ErrInvalidInput }

func invalidInput(param, message string) error {
	return &inputError{param: param, message: message}
}
