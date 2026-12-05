// Command metronome-setup creates Shadway's billing catalog (billable
// metrics, products, rate card, rates and the balance alert) in the Metronome
// account named by METRONOME_BEARER_TOKEN, and prints the value to use for
// SHADWAYD_METRONOME_CONFIG. It is safe to run repeatedly.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	catalogPath := flag.String("catalog", "", "catalog JSON file; defaults to the built-in standard catalog")
	flag.Parse()
	token := os.Getenv("METRONOME_BEARER_TOKEN")
	if token == "" {
		return errors.New("set METRONOME_BEARER_TOKEN")
	}
	raw := metronome.StandardCatalog
	if *catalogPath != "" {
		var err error
		if raw, err = os.ReadFile(*catalogPath); err != nil {
			return err
		}
	}
	catalog, err := metronome.ParseCatalog(raw)
	if err != nil {
		return err
	}
	// The ledger's plan terms are filled in by Provision; placeholders only
	// satisfy the constructor.
	ledger, err := metronome.New(metronome.Config{
		Token: token, RateCardID: "pending", CreditProductID: "pending",
		Plans: map[billing.Plan]metronome.PlanTerms{
			billing.PlanSandbox:   {CreditCents: 1},
			billing.PlanDeveloper: {SubscriptionProductID: "pending"},
			billing.PlanScale:     {SubscriptionProductID: "pending"},
		},
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := ledger.Provision(ctx, catalog)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return err
	}
	fmt.Printf("SHADWAYD_METRONOME_CONFIG='%s'\n", encoded)
	return nil
}
