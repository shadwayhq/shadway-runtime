package connections

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/oauth"

func newStateForTest(key []byte) (string, string, error) { return oauth.NewState(key) }
