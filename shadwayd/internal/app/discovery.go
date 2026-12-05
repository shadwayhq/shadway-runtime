package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/discovery"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// buildDiscovery assembles the first-run read. Each collaborator is
// optional: without a model the run gives the default ready-made jobs,
// without Exa it skips the website, and without the mailbox add-on it never
// reads mail. A person always gets a usable Home.
func buildDiscovery(cfg config.Config, store *storage.Store, cipher *secrets.Cipher, mailboxes *service.MailboxResources, registry *modeldriver.Registry, logger *slog.Logger) *discovery.Service {
	deps := discovery.Deps{Store: store, Logger: logger}
	if cfg.DiscoveryModel != "" && registry != nil {
		m, err := discovery.NewModel(registry, cfg.DiscoveryModel)
		if err != nil {
			logger.Error("discovery: model unavailable; suggestions fall back to defaults", "model", cfg.DiscoveryModel, "error", err)
		} else {
			deps.Model = m
		}
	}
	if cfg.ExaAPIKey != "" {
		deps.Website = &discovery.Exa{APIKey: cfg.ExaAPIKey, BaseURL: cfg.ExaBaseURL}
	}
	if mailboxes != nil && cfg.ComposioAPIKey != "" && cipher != nil {
		deps.Mailboxes = &discoveryMailboxes{store: store, cipher: cipher, resources: mailboxes, apiKey: cfg.ComposioAPIKey}
	}
	svc, err := discovery.New(deps)
	if err != nil {
		logger.Error("discovery: build service", "error", err)
		return nil
	}
	return svc
}

// Mine returns the mailbox this person connected: an active one first, then
// one that needs reconnecting, then the newest still waiting on consent.
func (d *discoveryMailboxes) Mine(ctx context.Context, orgID, mode, userID string) (*discovery.OwnMailbox, error) {
	rank := map[string]int{"active": 0, "requires_action": 1, "pending": 2}
	var best *service.MailboxResource
	after := ""
	for {
		page, err := d.resources.List(ctx, orgID, mode, 100, after)
		if err != nil {
			return nil, err
		}
		for i := range page.Mailboxes {
			mb := &page.Mailboxes[i]
			r, ok := rank[mb.Status]
			if !ok || mb.ConnectedBy != userID || userID == "" {
				continue
			}
			// Lists come newest first, so the first of a rank is the newest.
			if best == nil || r < rank[best.Status] {
				best = mb
			}
		}
		if !page.HasMore {
			break
		}
		after = page.NextCursor
	}
	if best == nil {
		return nil, nil
	}
	return &discovery.OwnMailbox{ID: best.ID, Provider: best.Provider, Status: best.Status, Address: best.Address}, nil
}

// discoveryMailboxes opens a workspace's connected Gmail or Outlook through
// the same Composio connection the mailbox capability sends from, so one
// consent covers reading for suggestions and sending in jobs.
type discoveryMailboxes struct {
	store     *storage.Store
	cipher    *secrets.Cipher
	resources *service.MailboxResources
	apiKey    string
}

func (d *discoveryMailboxes) OpenMail(ctx context.Context, orgID, mode, userID, mailboxID string) (discovery.Reader, error) {
	mb, err := d.resources.Get(ctx, orgID, mode, mailboxID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, discovery.ErrMailboxNotReady
	}
	if err != nil {
		return nil, err
	}
	// Someone else's inbox is never read for this person's suggestions. A
	// mailbox connected before owners were recorded has none, so it is read
	// for no one until its owner connects it again.
	if (mb.Provider != "gmail" && mb.Provider != "outlook") || mb.Status != "active" || mb.ConnectedBy == "" || mb.ConnectedBy != userID {
		return nil, discovery.ErrMailboxNotReady
	}
	row, err := d.store.GetManagedResource(ctx, mailboxID, orgID, mode)
	if err != nil {
		return nil, err
	}
	if len(row.CredentialsCiphertext) == 0 {
		return nil, discovery.ErrMailboxNotReady
	}
	plain, err := d.cipher.OpenFor(secrets.ManagedResourcePurpose(orgID, mode, mailboxID, "credentials"), row.CredentialsCiphertext)
	if err != nil {
		return nil, fmt.Errorf("discovery: open mailbox credential: %w", err)
	}
	var sealed struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(plain, &sealed); err != nil {
		return nil, fmt.Errorf("discovery: decode mailbox credential: %w", err)
	}
	// The ref is "toolkit|composio_user|connected_account" (mailbox.ParseRef).
	parts := strings.Split(sealed.Ref, "|")
	if len(parts) != 3 || parts[2] == "" {
		return nil, discovery.ErrMailboxNotReady
	}
	if mb.Provider == "outlook" {
		return &discovery.ComposioOutlook{APIKey: d.apiKey, ConnectedAccountID: parts[2]}, nil
	}
	return &discovery.ComposioGmail{APIKey: d.apiKey, ConnectedAccountID: parts[2]}, nil
}
