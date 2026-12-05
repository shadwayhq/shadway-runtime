package threads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// replyPreview receives what a person may see before a reply is validated.
// Either hook may be nil.
type replyPreview struct {
	// text receives prose deltas as the model writes them.
	text func(delta string) error
	// reset tells readers to drop the text shown so far.
	reset func()
	// job receives a start as soon as its job has streamed whole, before the
	// rest of the call has: the job, and the reply when it came first. The
	// turn is decoded but not validated. It is called at most once per call
	// and must not block the stream.
	job func(Turn)
}

// Capability is the catalog information a thread may use when proposing work.
type Capability struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	Status        string `json:"status"`
	ExecutionMode string `json:"execution_mode"`
	// Recipe marks an action built as a graph. A job finds those while it
	// runs, so drafting never chooses one; platform services and
	// developer-registered capabilities are chosen here as before.
	Recipe bool `json:"-"`
}

// ConnectedApp is an app the workspace has connected, which a draft may ask
// to use.
type ConnectedApp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// effectTypes are the kinds of change a draft may ask for in its apps.
var effectTypes = []string{"read", "create", "modify", "delete", "send", "commit_money", "change_access", "agree"}

// Model is the chat model: it answers, starts and steers jobs (respond.go),
// and narrates their progress. It interprets completions from the
// provider-neutral driver; provider selection and credentials belong to the
// composition root. It never calls a runtime mutation itself.
type Model struct {
	registry *modeldriver.Registry
	model    string
}

// NewModel checks that model resolves before any thread traffic reaches it.
func NewModel(registry *modeldriver.Registry, model string) (*Model, error) {
	if registry == nil {
		return nil, errors.New("threads: model registry is required")
	}
	if _, _, err := registry.Resolve(model); err != nil {
		return nil, fmt.Errorf("threads: resolve model: %w", err)
	}
	return &Model{registry: registry, model: model}, nil
}

// plan sends one request as a platform-internal call. Chat runs on Shadway's
// behalf, like the composer before it: the workspace's model policy does not
// refuse the chat model, and compute admission does not bill it to the
// workspace. What the chat launches runs under the workspace's policy.
func (m *Model) plan(ctx context.Context, driver modeldriver.Driver, req modeldriver.Request) (modeldriver.Completion, error) {
	return driver.Plan(admission.WithInternalCall(ctx), req)
}

// correction appends the reason a previous attempt was rejected. It goes last,
// after the cached prefix, so a retry costs only these few tokens more.
func correction(reason string) string {
	if reason == "" {
		return ""
	}
	return "\nYour previous answer to this message was rejected: " + reason + " Answer again without that mistake."
}

func selectable(capability Capability) bool {
	return !capability.Recipe && !strings.HasPrefix(capability.Name, "actions.") &&
		capability.Status == "active" && capability.ExecutionMode != "unavailable"
}

// validateReach checks that a draft asks only for apps the workspace has
// connected. The runtime checks again at Start; this lets the model correct
// itself while the person is still reading.
func validateReach(draft Draft, apps, connectable []ConnectedApp) error {
	for _, id := range draft.Apps {
		if !slices.ContainsFunc(apps, func(a ConnectedApp) bool { return a.ID == id }) {
			return fmt.Errorf("%w: %q is not a connected app; use an id from connectedApps", ErrInvalidReply, id)
		}
	}
	for _, id := range draft.Connect {
		if !slices.ContainsFunc(connectable, func(a ConnectedApp) bool { return a.ID == id }) {
			return fmt.Errorf("%w: %q is not an app the workspace can connect; use an id from connectableApps", ErrInvalidReply, id)
		}
	}
	return nil
}

// decodeStrict decodes exactly one JSON value with no unknown fields.
func decodeStrict(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if decoder.More() {
		return ErrInvalidReply
	}
	return nil
}
