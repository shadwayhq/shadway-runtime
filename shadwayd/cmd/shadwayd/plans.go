package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// backfillRow is one organization's outcome in the backfill report.
type backfillRow struct {
	OrganizationID string `json:"organization_id"`
	Action         string `json:"action"`
	PlanVersion    string `json:"plan_version,omitempty"`
	Error          string `json:"error,omitempty"`
}

// runPlans administers operational plans:
//
//	shadwayd plans backfill-sandbox [--apply]
//	shadwayd plans set --org ORG --plan developer|scale [--apply]
//
// backfill-sandbox activates the Sandbox plan for every organization that has
// no plan revision, bound to its earliest Clerk member as the verified owner.
// It exists because dispatch fails closed for a planless organization, and
// organizations admitted before admission-time activation have none. It is a
// dry run unless --apply is given; either way it prints one row per
// organization. An organization with no Clerk member has no verified owner to
// bind and is reported as skipped for an operator to resolve.
func runPlans(args []string) error {
	if len(args) > 0 && args[0] == "set" {
		return runPlansSet(args[1:])
	}
	if len(args) == 0 || args[0] != "backfill-sandbox" {
		return errors.New("plans: a subcommand is required (backfill-sandbox, set)")
	}
	flags := flag.NewFlagSet("plans backfill-sandbox", flag.ContinueOnError)
	apply := flags.Bool("apply", false, "activate plans; without it the command only reports")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	dsn := os.Getenv("SHADWAYD_APP_DATABASE_URL")
	if dsn == "" {
		return errors.New("plans: SHADWAYD_APP_DATABASE_URL is required")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("plans: open store: %w", err)
	}
	defer store.Close()

	orgs, err := store.ListPlanlessOrganizations(ctx)
	if err != nil {
		return fmt.Errorf("plans: list planless organizations: %w", err)
	}
	out := json.NewEncoder(os.Stdout)
	failed := 0
	for _, org := range orgs {
		row := backfillRow{OrganizationID: org.OrgID, Action: "would_activate"}
		switch {
		case org.OwnerUserID == "":
			row.Action = "skipped_no_owner"
		case *apply:
			plan, err := store.ActivateSandboxPlan(ctx, org.OrgID, org.OwnerUserID)
			if err != nil {
				row.Action, row.Error = "failed", err.Error()
				failed++
			} else {
				row.Action, row.PlanVersion = "activated", plan.Version
			}
		}
		if err := out.Encode(row); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("plans: %d of %d activations failed", failed, len(orgs))
	}
	return nil
}

// runPlansSet moves one organization to a standard paid plan, effective now,
// for an operator granting a plan outside checkout (a design partner, a
// founder's own workspace). It publishes the plan's limits only: it neither
// charges nor activates customer billing. It is a dry run unless --apply is
// given.
func runPlansSet(args []string) error {
	flags := flag.NewFlagSet("plans set", flag.ContinueOnError)
	org := flags.String("org", "", "organization id")
	plan := flags.String("plan", "", "standard plan: developer or scale")
	apply := flags.Bool("apply", false, "publish the plan; without it the command only reports")
	if err := flags.Parse(args); err != nil {
		return err
	}
	name := billingplan.Name(*plan)
	if *org == "" || (name != billingplan.Developer && name != billingplan.Scale) {
		return errors.New("plans set: --org and --plan developer|scale are required")
	}
	dsn := os.Getenv("SHADWAYD_APP_DATABASE_URL")
	if dsn == "" {
		return errors.New("plans: SHADWAYD_APP_DATABASE_URL is required")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("plans: open store: %w", err)
	}
	defer store.Close()

	from := "none"
	current, err := store.GetPlanEntitlement(ctx, *org)
	switch {
	case err == nil:
		from = string(current.Plan)
	case !errors.Is(err, storage.ErrNotFound):
		return fmt.Errorf("plans set: read current plan: %w", err)
	}
	row := map[string]string{"organization_id": *org, "from": from, "to": *plan, "action": "would_set"}
	if *apply {
		version := ids.New("plan")
		if err := store.PublishStandardPlan(ctx, *org, version, name, time.Now().UTC()); err != nil {
			return fmt.Errorf("plans set: publish: %w", err)
		}
		row["action"], row["plan_version"] = "set", version
	}
	return json.NewEncoder(os.Stdout).Encode(row)
}
