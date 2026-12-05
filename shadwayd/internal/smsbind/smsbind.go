// Package smsbind is the composition seam for the SMS provider. It is the only
// shadwayd package that imports providers/sms and holds the Telnyx messaging
// credentials, so the vendor stays confined here while the rest of the service
// works against the provisioning and channel ports.
//
// It assembles the vendor-neutral provider over a Telnyx messages client and
// drives sms_sender provisioning. A sender is a routing identity, not a vendor
// object: dispatch requires a pinned from number. Provisioning creates nothing
// at the vendor and settles immediately.
package smsbind

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/sms"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Config is the deployment material the SMS binding needs — project-level, set
// once at startup, never per task. MessagingProfileID routes sends that pin no
// from number. The legacy profile setting remains in configuration but is not
// used for sends because a deployment-wide profile cannot bind a tenant.
type Config struct {
	Store        *storage.Store
	TelnyxAPIKey string
	// MessagingProfileID is retained for configuration compatibility; sends
	// cannot use a shared profile without a tenant-bound sender allocation.
	MessagingProfileID string
	// BaseURL overrides the Telnyx API root for the fake backend.
	BaseURL string
	// Logger records failures that must not fail a send. Nil discards them.
	Logger *slog.Logger
}

// Binding is the assembled SMS provider plus its provisioner.
type Binding struct {
	client      *telnyxClient
	provider    *sms.Provider
	sender      *durableSender
	channel     *channel
	provisioner *Provisioner
}

// New assembles the SMS binding. It fails if the provider cannot be built (a
// missing key is a wiring bug, not a runtime condition).
func New(cfg Config) (*Binding, error) {
	if cfg.Store == nil {
		return nil, errors.New("smsbind: durable store is required")
	}
	client, err := newTelnyxClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("smsbind: build telnyx client: %w", err)
	}
	p, err := sms.New(client)
	if err != nil {
		return nil, fmt.Errorf("smsbind: build provider: %w", err)
	}
	lookup := func(ctx context.Context, id string) (sms.Message, error) {
		return client.GetMessage(ctx, shadway.Credentials{}, id)
	}
	sender := &durableSender{
		channel: p, store: cfg.Store, conversations: cfg.Store,
		guard: recipients.NewDispatchGuard(cfg.Store), lookup: lookup, log: cfg.Logger,
	}
	return &Binding{
		client: client, provider: p, sender: sender,
		channel:     &channel{sender: sender, store: cfg.Store},
		provisioner: &Provisioner{},
	}, nil
}

// SetJobControl installs the handoff port the intake actions call. It must be
// called once, before serving; until it is, handoffs fail as unconfigured.
func (b *Binding) SetJobControl(jobs JobControl) { b.channel.jobs = jobs }

// SetJudge installs the judge that backs up the reply patterns. Call it once,
// before serving; nil leaves replies to the patterns alone.
func (b *Binding) SetJudge(j shadway.Judge) { b.channel.judge = j }

// Descriptor is the provider's channel contract, for provider.Bind.
func (b *Binding) Descriptor() provider.Descriptor {
	d := b.provider.Descriptor()
	d.Actions = sms.AllActions
	d.Channel = b.channel
	return d
}

// Provisioner drives sms_sender resources.
func (b *Binding) Provisioner() *Provisioner { return b.provisioner }

// Vocabulary is the SMS action vocabulary the catalog activates from.
func Vocabulary() shadway.Vocabulary { return sms.AllActions }

// ManagedActions is the subset of SMS actions whose execution is enabled this
// milestone.
func ManagedActions() []string {
	return []string{
		sms.ActionSend, sms.ActionGetMessage, sms.ActionReply, sms.ActionReadConversation,
		sms.ActionAttachToJob, sms.ActionOpenJob, sms.ActionEscalate,
	}
}
