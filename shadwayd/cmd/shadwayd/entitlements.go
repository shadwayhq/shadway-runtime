package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/app"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// entitlementView is the operator-facing projection of an entitlement.
type entitlementView struct {
	Addon      string    `json:"addon"`
	Plan       string    `json:"plan,omitempty"`
	Status     string    `json:"status"`
	QuotaUnits *int64    `json:"quota_units"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func entitlementViewOf(e storage.Entitlement) entitlementView {
	return entitlementView{
		Addon: e.Addon, Plan: e.Plan, Status: e.Status, QuotaUnits: e.QuotaUnits,
		CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
}

// runEntitlements is the manual entitlement administration the beta runs on:
//
//	shadwayd entitlements grant   --org O --mode M (--addon A | --plan P) [--quota N]
//	shadwayd entitlements suspend --org O --mode M --addon A
//	shadwayd entitlements resume  --org O --mode M --addon A
//	shadwayd entitlements end     --org O --mode M --addon A
//	shadwayd entitlements list    --org O --mode M
//	shadwayd entitlements report  --org O --mode M [--since RFC3339]
//
// Granting provisions the add-on's backing resources; ending suspends them
// (releasing is a separate decision through the resources commands). The
// report compares metered usage and recorded provider charges for invoice
// reconciliation.
func runEntitlements(args []string) error {
	if len(args) == 0 {
		return errors.New("entitlements: a subcommand is required (grant, suspend, resume, end, list, report)")
	}
	sub, rest := args[0], args[1:]

	flags := flag.NewFlagSet("entitlements "+sub, flag.ContinueOnError)
	org := flags.String("org", "", "organization id")
	mode := flags.String("mode", "", "live or test")
	addon := flags.String("addon", "", "add-on name")
	plan := flags.String("plan", "", "plan name")
	quota := flags.Int64("quota", -1, "monthly unit quota; omit for unmetered")
	since := flags.String("since", "", "report window start (RFC 3339); default is the current month")
	if err := flags.Parse(rest); err != nil {
		return err
	}
	if *org == "" || *mode == "" {
		return errors.New("entitlements: --org and --mode are required")
	}
	var quotaUnits *int64
	if *quota >= 0 {
		quotaUnits = quota
	}

	ctx := context.Background()
	cfg, store, resources, err := buildResourceDeps(ctx)
	if err != nil {
		return err
	}
	defer store.Close()
	svc := entitlements.NewService(entitlements.Deps{
		Store: store, Resources: resources, Clock: cliClock{},
		Logger: slog.New(slog.NewTextHandler(os.Stderr, nil)),
	})

	// Granting an add-on activates the managed catalog for the tenant, so the
	// add-on's actions become runnable. It is idempotent and a no-op for the
	// non-grant subcommands.
	syncCatalog := func() error {
		if sub != "grant" {
			return nil
		}
		return app.SyncManagedCatalog(ctx, cfg, store, *org, *mode)
	}

	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")

	// grantResult is what every state-changing subcommand prints: the changed
	// entitlements plus what happened to each backing resource, so an operator
	// sees an unprovisionable resource immediately instead of discovering it at
	// execution time.
	type grantResult struct {
		Entitlements []entitlementView              `json:"entitlements"`
		Resources    []entitlements.ResourceOutcome `json:"resources"`
	}
	oneResult := func(ent storage.Entitlement, res []entitlements.ResourceOutcome, err error) error {
		if err != nil {
			return err
		}
		return out.Encode(grantResult{
			Entitlements: []entitlementView{entitlementViewOf(ent)}, Resources: res,
		})
	}

	switch sub {
	case "grant":
		switch {
		case *plan != "" && *addon != "":
			return errors.New("entitlements grant: use --addon or --plan, not both")
		case *plan != "":
			ents, res, err := svc.GrantPlan(ctx, *org, *mode, *plan, quotaUnits)
			if err != nil {
				return err
			}
			if err := syncCatalog(); err != nil {
				return err
			}
			views := make([]entitlementView, len(ents))
			for i, e := range ents {
				views[i] = entitlementViewOf(e)
			}
			return out.Encode(grantResult{Entitlements: views, Resources: res})
		case *addon != "":
			ent, res, err := svc.Grant(ctx, *org, *mode, *addon, "", quotaUnits)
			if err != nil {
				return err
			}
			if err := syncCatalog(); err != nil {
				return err
			}
			return oneResult(ent, res, nil)
		default:
			return errors.New("entitlements grant: --addon or --plan is required")
		}
	case "suspend":
		if *addon == "" {
			return errors.New("entitlements suspend: --addon is required")
		}
		return oneResult(svc.Suspend(ctx, *org, *mode, *addon))
	case "resume":
		if *addon == "" {
			return errors.New("entitlements resume: --addon is required")
		}
		return oneResult(svc.Resume(ctx, *org, *mode, *addon))
	case "end":
		if *addon == "" {
			return errors.New("entitlements end: --addon is required")
		}
		return oneResult(svc.End(ctx, *org, *mode, *addon))
	case "list":
		ents, err := store.ListEntitlements(ctx, *org, *mode)
		if err != nil {
			return err
		}
		views := make([]entitlementView, len(ents))
		for i, e := range ents {
			views[i] = entitlementViewOf(e)
		}
		return out.Encode(views)
	case "report":
		var start time.Time
		if *since != "" {
			start, err = time.Parse(time.RFC3339, *since)
			if err != nil {
				return fmt.Errorf("entitlements report: parse --since: %w", err)
			}
		}
		report, err := svc.Reconcile(ctx, *org, *mode, start)
		if err != nil {
			return err
		}
		return out.Encode(report)
	default:
		return fmt.Errorf("entitlements: unknown subcommand %q", sub)
	}
}
