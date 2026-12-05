package audit

import (
	"errors"
	"net/netip"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrNoActor is a principal the audit log cannot name: neither a person nor an
// API key. Auth always sets one, so it marks a wiring bug.
var ErrNoActor = errors.New("audit: principal names no user or API key")

// Change is one workspace change to record.
type Change struct {
	Action      string
	OperationID string
	TargetType  string
	TargetID    string
	RequestID   string
	Status      int
	UserAgent   string
	// IP is the peer address; the zero Addr records none.
	IP netip.Addr
}

// NewEvent builds the audit row for a change made by p. The middleware uses it
// for every audited operation, and a service that makes a change on the
// caller's behalf beyond the operation itself (a thread creating the agent and
// mandate it launches) uses it to record that change the same way.
func NewEvent(p reqctx.Principal, c Change) (storage.NewAuditEvent, error) {
	event := storage.NewAuditEvent{
		ID:          ids.New("aud"),
		OrgID:       p.OrgID,
		Mode:        p.Mode,
		Action:      c.Action,
		OperationID: c.OperationID,
		TargetType:  c.TargetType,
		TargetID:    c.TargetID,
		ActorID:     p.ActorID,
		RequestID:   c.RequestID,
		Status:      c.Status,
		UserAgent:   c.UserAgent,
		IP:          c.IP,
	}
	// A human session names the person even though a machine actor also
	// backs it; an API key is named by the key.
	switch {
	case p.HumanUserID != "":
		event.ActorType = "user"
		event.ActorUserID = p.HumanUserID
	case p.APIKeyID != "":
		event.ActorType = "api_key"
		event.APIKeyID = p.APIKeyID
	default:
		return storage.NewAuditEvent{}, ErrNoActor
	}
	return event, nil
}
