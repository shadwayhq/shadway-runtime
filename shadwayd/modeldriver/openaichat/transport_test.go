package openaichat_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver/openaichat"
)

func TestTransportErrorSeparatesClientTimeoutFromCancellation(t *testing.T) {
	t.Parallel()
	// net/http reports its own Client.Timeout as a wrapped DeadlineExceeded,
	// while the caller's context is still live.
	clientTimeout := fmt.Errorf("read response: %w", context.DeadlineExceeded)

	err := openaichat.TransportError(context.Background(), "openrouter", clientTimeout)
	var de *modeldriver.Error
	if !errors.As(err, &de) || de.Class != modeldriver.ClassTransient {
		t.Fatalf("a client-imposed timeout must be a transient vendor fault the loop retries, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = openaichat.TransportError(ctx, "openrouter", fmt.Errorf("send: %w", context.Canceled))
	if errors.As(err, &de) {
		t.Fatalf("the caller's own cancellation must pass through unclassified, got %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation must stay matchable, got %v", err)
	}
}
