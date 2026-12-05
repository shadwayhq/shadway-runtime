package app

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
)

// TestProtectedPoolIsCounted keeps the connection budget honest: config counts
// the protected pool at a fixed size that protectedstore must actually use.
func TestProtectedPoolIsCounted(t *testing.T) {
	if config.ProtectedPoolConns != protectedstore.MaxPoolConns {
		t.Fatalf("config counts %d protected connections, protectedstore opens %d",
			config.ProtectedPoolConns, protectedstore.MaxPoolConns)
	}
}
