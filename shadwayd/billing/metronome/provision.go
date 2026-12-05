package metronome

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	sdk "github.com/Metronome-Industries/metronome-go/v3"
	"github.com/Metronome-Industries/metronome-go/v3/shared"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
)

// StandardCatalog is Shadway's price list: the products, plans and rates
// Provision creates in a Metronome account.
//
//go:embed catalog.json
var StandardCatalog []byte

// Catalog describes the Metronome objects Shadway bills through. Prices are
// USD cents per priced unit.
type Catalog struct {
	RateCard        string                       `json:"rate_card"`
	RatesStartingAt time.Time                    `json:"rates_starting_at"`
	CreditProduct   string                       `json:"credit_product"`
	Plans           map[billing.Plan]CatalogPlan `json:"plans"`
	Meters          []CatalogMeter               `json:"meters"`
}

// CatalogPlan is one plan's subscription product and monthly credit.
// Sandbox has no product: it is free.
type CatalogPlan struct {
	Product     string `json:"product,omitempty"`
	PriceCents  int64  `json:"price_cents,omitempty"`
	CreditCents int64  `json:"credit_cents"`
}

// CatalogMeter is one billable meter: its billable metric, its usage product
// and either a flat price or prices per pricing group.
type CatalogMeter struct {
	Meter      string   `json:"meter"`
	Product    string   `json:"product"`
	DivideBy   float64  `json:"divide_by,omitempty"`
	PriceCents float64  `json:"price_cents,omitempty"`
	GroupKeys  []string `json:"group_keys,omitempty"`
	Rates      []struct {
		Group      map[string]string `json:"group"`
		PriceCents float64           `json:"price_cents"`
	} `json:"rates,omitempty"`
}

// Provisioned is what shadwayd needs from a provisioned account: the value of
// SHADWAYD_METRONOME_CONFIG.
type Provisioned struct {
	RateCardID      string                     `json:"rate_card_id"`
	CreditProductID string                     `json:"credit_product_id"`
	Plans           map[billing.Plan]PlanTerms `json:"plans"`
}

// ParseCatalog decodes and checks a catalog.
func ParseCatalog(raw []byte) (Catalog, error) {
	var c Catalog
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return Catalog{}, fmt.Errorf("metronome: decode catalog: %w", err)
	}
	if c.RateCard == "" || c.CreditProduct == "" || c.RatesStartingAt.IsZero() || c.RatesStartingAt.Truncate(time.Hour) != c.RatesStartingAt {
		return Catalog{}, errors.New("metronome: catalog needs a rate card, a credit product and an hour-aligned rate start")
	}
	for _, plan := range []billing.Plan{billing.PlanSandbox, billing.PlanDeveloper, billing.PlanScale} {
		terms, ok := c.Plans[plan]
		if !ok || plan.Paid() != (terms.Product != "") || (plan.Paid() && terms.PriceCents <= 0) {
			return Catalog{}, fmt.Errorf("metronome: catalog plan %q is incomplete", plan)
		}
	}
	for _, m := range c.Meters {
		if m.Meter == "" || m.Product == "" || (len(m.GroupKeys) == 0) != (len(m.Rates) == 0) {
			return Catalog{}, fmt.Errorf("metronome: catalog meter %q is incomplete", m.Meter)
		}
	}
	return c, nil
}

// Provision creates whatever part of the catalog the account is missing and
// returns the IDs shadwayd is configured with. Everything is matched by name,
// so running it again, or after a partial failure, creates nothing twice. It
// only adds: a changed price is added as a new rate, never edited in place.
func (l *Ledger) Provision(ctx context.Context, c Catalog) (Provisioned, error) {
	metrics, err := l.metricsByName(ctx)
	if err != nil {
		return Provisioned{}, err
	}
	products, err := l.productsByName(ctx)
	if err != nil {
		return Provisioned{}, err
	}
	product := func(name string, params sdk.V1ContractProductNewParams) (string, error) {
		if existing, ok := products[name]; ok {
			// Tags decide what credit may pay for, so an existing product
			// missing one is corrected rather than left as is.
			for _, tag := range params.Tags {
				if !slices.Contains(existing.tags, tag) {
					if _, err := l.api.V1.Contracts.Products.Update(ctx, sdk.V1ContractProductUpdateParams{
						ProductID: existing.id, StartingAt: c.RatesStartingAt, Tags: append(existing.tags, params.Tags...),
					}); err != nil {
						return "", fmt.Errorf("metronome: tag product %q: %w", name, err)
					}
					break
				}
			}
			return existing.id, nil
		}
		params.Name = name
		created, err := l.api.V1.Contracts.Products.New(ctx, params)
		if err != nil {
			return "", fmt.Errorf("metronome: create product %q: %w", name, err)
		}
		products[name] = catalogProduct{id: created.Data.ID, tags: params.Tags}
		return created.Data.ID, nil
	}

	out := Provisioned{Plans: map[billing.Plan]PlanTerms{}}
	if out.CreditProductID, err = product(c.CreditProduct, sdk.V1ContractProductNewParams{Type: "FIXED"}); err != nil {
		return Provisioned{}, err
	}
	type pendingRate struct {
		productID string
		cents     float64
		group     map[string]string
		monthly   bool
	}
	var rates []pendingRate
	for _, plan := range slices.Sorted(maps.Keys(c.Plans)) {
		terms := c.Plans[plan]
		out.Plans[plan] = PlanTerms{CreditCents: terms.CreditCents}
		if terms.Product == "" {
			continue
		}
		id, err := product(terms.Product, sdk.V1ContractProductNewParams{Type: "SUBSCRIPTION"})
		if err != nil {
			return Provisioned{}, err
		}
		out.Plans[plan] = PlanTerms{SubscriptionProductID: id, CreditCents: terms.CreditCents}
		rates = append(rates, pendingRate{productID: id, cents: float64(terms.PriceCents), monthly: true})
	}
	for _, m := range c.Meters {
		metricName := "shadway " + m.Meter
		metricID, ok := metrics[metricName]
		if !ok {
			params := sdk.V1BillableMetricNewParams{
				Name:            metricName,
				AggregationType: "SUM",
				AggregationKey:  sdk.String("quantity"),
				EventTypeFilter: shared.EventTypeFilterParam{InValues: []string{billing.UsageEventType}},
				PropertyFilters: []shared.PropertyFilterParam{
					{Name: "meter", Exists: sdk.Bool(true), InValues: []string{m.Meter}},
					{Name: "quantity", Exists: sdk.Bool(true)},
				},
			}
			if len(m.GroupKeys) > 0 {
				params.GroupKeys = [][]string{m.GroupKeys}
				for _, key := range m.GroupKeys {
					params.PropertyFilters = append(params.PropertyFilters, shared.PropertyFilterParam{Name: key, Exists: sdk.Bool(true)})
				}
			}
			created, err := l.api.V1.BillableMetrics.New(ctx, params)
			if err != nil {
				return Provisioned{}, fmt.Errorf("metronome: create billable metric %q: %w", metricName, err)
			}
			metricID = created.Data.ID
		}
		params := sdk.V1ContractProductNewParams{Type: "USAGE", BillableMetricID: sdk.String(metricID), PricingGroupKey: m.GroupKeys, Tags: []string{UsageProductTag}}
		if m.DivideBy > 1 {
			params.QuantityConversion = sdk.QuantityConversionParam{ConversionFactor: m.DivideBy, Operation: "DIVIDE"}
		}
		productID, err := product(m.Product, params)
		if err != nil {
			return Provisioned{}, err
		}
		if len(m.Rates) == 0 {
			rates = append(rates, pendingRate{productID: productID, cents: m.PriceCents})
		}
		for _, r := range m.Rates {
			rates = append(rates, pendingRate{productID: productID, cents: r.PriceCents, group: r.Group})
		}
	}

	if out.RateCardID, err = l.rateCard(ctx, c.RateCard); err != nil {
		return Provisioned{}, err
	}
	existing, err := l.rateKeys(ctx, out.RateCardID, c.RatesStartingAt)
	if err != nil {
		return Provisioned{}, err
	}
	var add []sdk.V1ContractRateCardRateAddManyParamsRate
	for _, r := range rates {
		if existing[rateKey(r.productID, r.group, r.cents)] {
			continue
		}
		rate := sdk.V1ContractRateCardRateAddManyParamsRate{
			ProductID: r.productID, Entitled: true, RateType: "FLAT", Price: sdk.Float(r.cents),
			StartingAt: c.RatesStartingAt, PricingGroupValues: r.group, CreditTypeID: sdk.String(usdCents),
		}
		if r.monthly {
			rate.BillingFrequency = "MONTHLY"
		}
		add = append(add, rate)
	}
	for batch := range slices.Chunk(add, 100) {
		if _, err := l.api.V1.Contracts.RateCards.Rates.AddMany(ctx, sdk.V1ContractRateCardRateAddManyParams{RateCardID: out.RateCardID, Rates: batch}); err != nil {
			return Provisioned{}, fmt.Errorf("metronome: add rates: %w", err)
		}
	}

	// Fires the moment any customer's balance reaches zero, so a spent
	// account is blocked within seconds rather than at the next refresh.
	_, err = l.api.V1.Alerts.New(ctx, sdk.V1AlertNewParams{
		AlertType:     "low_remaining_contract_credit_and_commit_balance_reached",
		Name:          "Shadway balance exhausted",
		Threshold:     0,
		CreditTypeID:  sdk.String(usdCents),
		UniquenessKey: sdk.String("shadway:alert:balance-exhausted"),
	})
	if err != nil && !isConflict(err) {
		return Provisioned{}, fmt.Errorf("metronome: create balance alert: %w", err)
	}
	return out, nil
}

func (l *Ledger) metricsByName(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	pager := l.api.V1.BillableMetrics.ListAutoPaging(ctx, sdk.V1BillableMetricListParams{})
	for pager.Next() {
		if m := pager.Current(); m.ArchivedAt.IsZero() {
			out[m.Name] = m.ID
		}
	}
	if err := pager.Err(); err != nil {
		return nil, fmt.Errorf("metronome: list billable metrics: %w", err)
	}
	return out, nil
}

type catalogProduct struct {
	id   string
	tags []string
}

func (l *Ledger) productsByName(ctx context.Context) (map[string]catalogProduct, error) {
	out := map[string]catalogProduct{}
	pager := l.api.V1.Contracts.Products.ListAutoPaging(ctx, sdk.V1ContractProductListParams{})
	for pager.Next() {
		if p := pager.Current(); p.ArchivedAt.IsZero() {
			out[p.Current.Name] = catalogProduct{id: p.ID, tags: p.Current.Tags}
		}
	}
	if err := pager.Err(); err != nil {
		return nil, fmt.Errorf("metronome: list products: %w", err)
	}
	return out, nil
}

func (l *Ledger) rateCard(ctx context.Context, name string) (string, error) {
	pager := l.api.V1.Contracts.RateCards.ListAutoPaging(ctx, sdk.V1ContractRateCardListParams{Body: map[string]any{}})
	for pager.Next() {
		if card := pager.Current(); card.Name == name {
			return card.ID, nil
		}
	}
	if err := pager.Err(); err != nil {
		return "", fmt.Errorf("metronome: list rate cards: %w", err)
	}
	created, err := l.api.V1.Contracts.RateCards.New(ctx, sdk.V1ContractRateCardNewParams{Name: name, FiatCreditTypeID: sdk.String(usdCents)})
	if err != nil {
		return "", fmt.Errorf("metronome: create rate card: %w", err)
	}
	return created.Data.ID, nil
}

func (l *Ledger) rateKeys(ctx context.Context, rateCardID string, at time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	pager := l.api.V1.Contracts.RateCards.Rates.ListAutoPaging(ctx, sdk.V1ContractRateCardRateListParams{RateCardID: rateCardID, At: at})
	for pager.Next() {
		r := pager.Current()
		out[rateKey(r.ProductID, r.PricingGroupValues, r.Rate.Price)] = true
	}
	if err := pager.Err(); err != nil {
		return nil, fmt.Errorf("metronome: list rates: %w", err)
	}
	return out, nil
}

func rateKey(productID string, group map[string]string, cents float64) string {
	var b strings.Builder
	b.WriteString(productID)
	for _, key := range slices.Sorted(maps.Keys(group)) {
		fmt.Fprintf(&b, "|%s=%s", key, group[key])
	}
	fmt.Fprintf(&b, "|%g", cents)
	return b.String()
}
