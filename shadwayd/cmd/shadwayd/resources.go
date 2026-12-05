package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/app"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// resourceView is the operator-facing projection of a managed resource. It
// deliberately omits every ciphertext column: operator output must never carry
// provider identifiers or credentials, encrypted or not.
type resourceView struct {
	ID                string    `json:"id"`
	OrgID             string    `json:"organization_id"`
	Mode              string    `json:"mode"`
	ResourceType      string    `json:"resource_type"`
	Provider          string    `json:"provider"`
	Status            string    `json:"status"`
	WebhookConfigured bool      `json:"webhook_configured"`
	Attributes        any       `json:"attributes"`
	LastError         string    `json:"last_error,omitempty"`
	OpAttempts        int32     `json:"op_attempts"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func viewOf(r storage.ManagedResource) resourceView {
	var attrs any
	// Attributes are stored as JSON; a decode failure falls back to the raw
	// string rather than hiding the row from the operator.
	if err := json.Unmarshal(r.Attributes, &attrs); err != nil {
		attrs = string(r.Attributes)
	}
	return resourceView{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, ResourceType: r.ResourceType,
		Provider: r.Provider, Status: r.Status, WebhookConfigured: r.WebhookConfigured,
		Attributes: attrs, LastError: r.LastError, OpAttempts: r.OpAttempts,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// runResources is the operator surface for managed resources:
//
//	shadwayd resources list      --org O --mode M [--type T] [--status S] [--limit N]
//	shadwayd resources inspect   --org O --mode M --id mr_...
//	shadwayd resources provision --org O --mode M --type T --key K [--attributes JSON]
//	shadwayd resources retry     --org O --mode M --id mr_...
//	shadwayd resources reassign  --org O --mode M --id mr_...
//	shadwayd resources suspend   --org O --mode M --id mr_...
//	shadwayd resources release   --org O --mode M --id mr_...
//	shadwayd resources connect-url --org O --mode M --id mr_...
//
// connect-url prints a pending mailbox's one-time OAuth link — sealed in
// credentials, deliberately kept out of the operator-visible attributes.
//
// These are explicit operator actions against the same state machine the
// reconciler drives, so a stuck resource is fixed with the exact code paths
// production uses — not ad hoc SQL.
func runResources(args []string) error {
	if len(args) == 0 {
		return errors.New("resources: a subcommand is required (list, inspect, provision, retry, reassign, suspend, release, connect-url)")
	}
	sub, rest := args[0], args[1:]

	flags := flag.NewFlagSet("resources "+sub, flag.ContinueOnError)
	org := flags.String("org", "", "organization id")
	mode := flags.String("mode", "", "live or test")
	id := flags.String("id", "", "managed resource id")
	resourceType := flags.String("type", "", "resource type")
	status := flags.String("status", "", "status filter")
	key := flags.String("key", "", "idempotency key for provision")
	attributes := flags.String("attributes", "{}", "requested attributes as JSON")
	limit := flags.Int("limit", 50, "maximum rows to list")
	if err := flags.Parse(rest); err != nil {
		return err
	}
	if *org == "" || *mode == "" {
		return errors.New("resources: --org and --mode are required")
	}

	ctx := context.Background()
	_, store, svc, err := buildResourceDeps(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")

	needID := func() error {
		if *id == "" {
			return fmt.Errorf("resources %s: --id is required", sub)
		}
		return nil
	}

	switch sub {
	case "list":
		var filter storage.ManagedResourceFilter
		if *resourceType != "" {
			filter.ResourceTypes = []string{*resourceType}
		}
		if *status != "" {
			filter.Statuses = []string{*status}
		}
		rows, err := store.ListManagedResources(ctx, *org, *mode, filter, int32(*limit), nil, nil)
		if err != nil {
			return err
		}
		views := make([]resourceView, len(rows))
		for i, r := range rows {
			views[i] = viewOf(r)
		}
		return out.Encode(views)
	case "inspect":
		if err := needID(); err != nil {
			return err
		}
		row, err := store.GetManagedResource(ctx, *id, *org, *mode)
		if err != nil {
			return err
		}
		costs, err := store.ListProviderCostsByResource(ctx, *id, *org, *mode)
		if err != nil {
			return err
		}
		return out.Encode(struct {
			Resource resourceView           `json:"resource"`
			Costs    []storage.ProviderCost `json:"costs"`
		}{viewOf(row), costs})
	case "provision":
		if *resourceType == "" || *key == "" {
			return errors.New("resources provision: --type and --key are required")
		}
		row, err := svc.Provision(ctx, *org, *mode, provisioning.ProvisionSpec{
			ResourceType: *resourceType, IdempotencyKey: *key, Attributes: []byte(*attributes),
		})
		if err != nil {
			return err
		}
		return out.Encode(viewOf(row))
	case "retry":
		if err := needID(); err != nil {
			return err
		}
		row, err := svc.Repair(ctx, *id, *org, *mode)
		if err != nil {
			return err
		}
		return out.Encode(viewOf(row))
	case "reassign":
		if err := needID(); err != nil {
			return err
		}
		row, err := svc.Reassign(ctx, *id, *org, *mode)
		if err != nil {
			return err
		}
		return out.Encode(viewOf(row))
	case "suspend":
		if err := needID(); err != nil {
			return err
		}
		row, err := svc.Suspend(ctx, *id, *org, *mode)
		if err != nil {
			return err
		}
		return out.Encode(viewOf(row))
	case "release":
		if err := needID(); err != nil {
			return err
		}
		row, err := svc.Release(ctx, *id, *org, *mode)
		if err != nil {
			return err
		}
		return out.Encode(viewOf(row))
	case "connect-url":
		if err := needID(); err != nil {
			return err
		}
		creds, err := svc.OpenCredentials(ctx, *id, *org, *mode)
		if err != nil {
			return err
		}
		var pending struct {
			ConnectURL string `json:"connect_url"`
		}
		if err := json.Unmarshal(creds, &pending); err != nil || pending.ConnectURL == "" {
			return fmt.Errorf("resources connect-url: resource %s has no pending connect URL", *id)
		}
		return out.Encode(struct {
			ConnectURL string `json:"connect_url"`
		}{pending.ConnectURL})
	default:
		return fmt.Errorf("resources: unknown subcommand %q", sub)
	}
}

// buildResourceDeps wires the graph the operator commands need: the store, the
// cipher, and the provisioning service with this binary's provider bindings —
// the same graph app.Build assembles for the serving path, so a stuck resource is
// fixed through the exact provisioners production runs. It reads the full serving
// configuration, since the managed providers need their keys.
func buildResourceDeps(ctx context.Context) (config.Config, *storage.Store, *provisioning.Service, error) {
	cfg, err := config.Load()
	if err != nil {
		return config.Config{}, nil, nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(cfg.WebhookMasterKey)
	if err != nil {
		return config.Config{}, nil, nil, fmt.Errorf("resources: decode master key: %w", err)
	}
	cipher, err := secrets.NewCipher(raw)
	if err != nil {
		return config.Config{}, nil, nil, fmt.Errorf("resources: build cipher: %w", err)
	}
	store, err := storage.New(ctx, cfg.AppDatabaseURL)
	if err != nil {
		return config.Config{}, nil, nil, fmt.Errorf("resources: open store: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	svc, err := app.BuildProvisioningService(cfg, store, cipher, cliClock{}, logger)
	if err != nil {
		store.Close()
		return config.Config{}, nil, nil, err
	}
	return cfg, store, svc, nil
}

// cliClock is the operator commands' real clock; the serving path injects its
// own through app.Build.
type cliClock struct{}

func (cliClock) Now() time.Time { return time.Now().UTC() }
