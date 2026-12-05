# Billing

Shadway bills through two providers:

- **Metronome** holds each organization's contract, rates metered usage, grants
  plan credits, sells prepaid top-ups, and computes the balance.
- **Stripe** stores the customer's card and collects the invoices Metronome
  sends it.

Shadway meters usage, sends it to Metronome, and caches each account's balance
and payment state so it can pause live work when the money runs out. Shadway
never computes a price, a balance, or an invoice.

## How it works

### Plans

| Plan | Price | Monthly credit | Top-ups |
|---|---|---|---|
| Sandbox | Free | $5, first organization per person | No |
| Developer | $99/month, charged in advance | $25 | Yes |
| Scale | $499/month, charged in advance | $100 | Yes |

The Sandbox credit goes only to the first organization a person puts on
Sandbox; later Sandbox organizations start with no credit. Sandbox quotas are
likewise shared across a person's organizations.

Usage is drawn from the monthly credit first, then from purchased top-ups.
Monthly credit does not roll over. Purchased credit carries over across months
and plan changes.

Operational limits (execution slots, open mandates, request rates, Sandbox
quotas) come from `shadwayd/internal/billingplan` and apply the moment a plan
takes effect.

### One contract per organization

Each organization gets one Metronome customer, whose ingest alias is the
organization ID, and one long-lived contract. A plan is a set of terms on that
contract:

- a monthly subscription for the plan's product (none for Sandbox)
- a recurring credit tied to that subscription

A plan change is one contract edit that ends the current terms and starts the
new ones. Top-ups are payment-gated commits on the same contract, so they
survive plan changes.

### Lifecycle

1. **Enroll.** The dashboard calls `POST /v1/billing/plan_changes` with
   `{"plan": "sandbox"}`. Shadway creates the Stripe customer, the Metronome
   customer linked to it, and the contract. Usage is billed from this moment;
   nothing earlier is charged.
2. **Save a card.** `POST /v1/billing/payment_sessions` returns Stripe
   Checkout (`kind: setup`) when no card is on file, or the Stripe customer
   portal (`kind: manage`) afterward. The sync worker makes the saved card the
   default for invoices.
3. **Upgrade.** A paid plan requires a saved card. The new plan's
   subscription and credit start at the current hour (Metronome terms are
   hour-aligned), so the credit is usable at once; the old plan's terms end
   at the next hour. Metronome invoices the prorated subscription right away,
   and Stripe charges it when it finalizes the invoice, about an hour later.
   Credit left on the old plan is prorated away.
4. **Downgrade or cancel.** Moving to a lower plan, including Sandbox, takes
   effect when the current paid period ends. The response reports
   `status: scheduled`. A second change is refused until the scheduled one
   takes effect.
5. **Top up.** `POST /v1/billing/topups` adds a payment-gated commit. Stripe
   charges the card; the credit becomes spendable, and the top-up `paid`, once
   the invoice is paid. Only one top-up can await payment at a time.

Every mutation takes an `Idempotency-Key`. Repeating a key returns the original
outcome; a request interrupted partway resumes where it stopped. Every
provider write carries a uniqueness key derived from the same identity, so a
retry never creates a second customer, contract, plan change, or charge.

### Pausing work when money runs out

`billing_accounts.usage_blocked` is true when an enrolled organization's
Metronome balance is at or below zero, when Stripe has an open invoice with a
failed payment attempt (a declined top-up excepted), or while a chargeback is
open or lost. An upgrade's limits and credit apply before its first charge
settles; a declined charge blocks the account as soon as Stripe reports it.
While it is true:

- New live mandates are refused with `payment_required`.
- New live provider effects (email, SMS, calls, search, browser runs) are
  denied with `payment_required`.
- Running tasks pause at their next wake and stop their external operations.
- A sweep cancels live operations whose parent task is waiting, such as an
  open phone call.

Test-mode work is never gated. Organizations that never chose a plan are
never gated.

The flag clears on its own when the balance or payment recovers: a top-up is
paid, a new month's credit is granted, the card is fixed in the portal, or a
dispute is won. An inquiry (a dispute warning) never pauses work.

**Overage is bounded, not zero.** The gate reads a cached balance, so usage
can run past zero for Metronome's rating delay plus up to 5 minutes before
the next refresh (the zero-balance alert usually makes it faster). Work
already running at that point also finishes its current step. Metronome
invoices the overage at period end. Plan limits (execution slots, maximum
call and session lengths, request rates) bound how much can run in that
window. An account whose balance has never been read (a new account while
Metronome is unreachable) is not gated until the first read succeeds.

### Keeping the cache fresh

The sync worker reads Metronome's net balance (including usage on draft
invoices) and Stripe's card and delinquency state into `billing_accounts`. An
account is refreshed:

- right after any Metronome or Stripe webhook that mentions its customer
- right after a plan change or payment session
- every 5 minutes while it has newly exported usage, so running out is
  noticed quickly
- every hour while it is blocked, so a new month's credit unblocks it
- at least once a day

A failed refresh keeps the last good snapshot, records `sync_error`, and
retries a minute later.

The refresh also settles top-ups still pending after two minutes by reading
their Stripe invoice, so a lost `invoice.paid` or `invoice.payment_failed`
webhook never leaves a top-up pending.

## Metering

Every live usage row enqueues a `billing_outbox` row in the same transaction.
The export worker sends batches of up to 100 events to Metronome's ingest API.
Each event's `transaction_id` is derived from its usage row, so a resend after
a timeout never double-counts.

Event shape:

```json
{
  "transaction_id": "sw_<sha256 of the usage row ID>",
  "customer_id": "<Metronome customer ID>",
  "event_type": "shadway.usage",
  "timestamp": "2026-10-01T14:03:12Z",
  "properties": {
    "meter": "model_output_tokens",
    "quantity": 1834,
    "unit": "token",
    "mandate_id": "mnd_...",
    "adapter": "anthropic",
    "model": "claude-sonnet-4-5",
    "cache_lifetime": "5m"
  }
}
```

`adapter`, `model` and `cache_lifetime` appear only on model meters. No other
dimension leaves Shadway.

Billable meters:

| Meter | Unit | Recorded by |
|---|---|---|
| `model_uncached_input_tokens` | token | every managed model call |
| `model_output_tokens` | token | every managed model call |
| `model_cache_read_tokens` | token | every managed model call |
| `model_cache_write_tokens` | token | every managed model call; `cache_lifetime` is `5m`, `1h` or `unknown` |
| `phone_connected_milliseconds` | millisecond | each completed call |
| `sms_outbound_segments` | segment | each accepted SMS |
| `email_sent_count` | count | each accepted send or reply |
| `standard_search_count` | count | each search or find |
| `deep_search_count` | count | each deep search |
| `browser_active_milliseconds` | millisecond | each browser session; a run that waits for input bills each session separately |
| `additional_us_number_periods` | month | each active number beyond the plan's included numbers, at the start of each month it is held |

The outbox marks everything else `skipped` with a reason: operational meters,
model calls on a customer's own API key, usage before enrollment, and usage of
organizations that never enrolled. Rows still pending after 33 days (near
Metronome's deduplication window) are `quarantined` for an operator.

## Setup

You need a Metronome account connected to a Stripe account. Do the Metronome
and Stripe steps in each provider's sandbox first, then repeat them in
production.

### 1. Connect Metronome to Stripe

In Metronome, open **Settings > Integrations** and connect Stripe. Metronome
then pushes each invoice to Stripe and Stripe charges it automatically. To
charge tax, turn on Stripe Tax in both products and set
`SHADWAYD_BILLING_STRIPE_TAX=true`.

### 2. Create the catalog

Run the setup command with the Metronome token for the account you are
provisioning:

```sh
cd shadwayd/billing/metronome
METRONOME_BEARER_TOKEN=... go run ./cmd/metronome-setup
```

It creates whatever is missing and prints the `SHADWAYD_METRONOME_CONFIG`
value for step 5. Running it again creates nothing twice. It sets up:

- one billable metric per billable meter (event type `shadway.usage`, sum of
  `quantity`, filtered on `meter`)
- one usage product per meter, tagged `shadway-usage`, converting to the
  priced unit (minutes, millions of tokens)
- the Developer and Scale subscription products, and the credit product that
  plan credits and top-ups draw on
- the `Shadway standard` rate card with every price below
- a zero-balance alert for all customers, which triggers an immediate sync
  when an account runs out

Plan credits and top-ups apply only to `shadway-usage` products, so they
never pay the plan's own subscription charge.

The prices live in `shadwayd/billing/metronome/catalog.json`. To change a
price, edit the file and rerun the command; it adds the new rate and never
edits an existing one.

| Product | Price |
|---|---|
| Developer subscription | $99.00 per month |
| Scale subscription | $499.00 per month |
| Phone | $0.75 per connected minute |
| SMS | $0.04 per outbound segment |
| Email | $0.02 per accepted send |
| Standard search | $0.03 per query |
| Deep search | $0.06 per query |
| Browser | $0.02 per active minute |
| Additional US number | $5.00 per month |

Model rates are per million tokens, priced by adapter and the model the agent
requested (not the vendor's dated snapshot name):

| Model | Agent model id | Input | Output | Cache read | Cache write (5m) | Cache write (1h) |
|---|---|---|---|---|---|---|
| Claude Fable 5.1 | `anthropic/claude-fable-5-1` | $10.00 | $50.00 | $0.25 | $12.50 | $20.00 |
| Claude Opus 5.5 | `anthropic/claude-opus-5-5` | $4.00 | $20.00 | $0.20 | $5.00 | $8.00 |
| Claude Sonnet 5 | `anthropic/claude-sonnet-5` | $2.00 | $10.00 | $0.20 | $2.50 | $4.00 |
| Claude Haiku 5.5 | `anthropic/claude-haiku-5-5`, `openrouter/anthropic/claude-haiku-5.5` | $0.10 | $0.50 | $0.01 | $0.125 | $0.20 |
| GPT-6 Astra | `openrouter/openai/gpt-6-astra` | $10.00 | $50.00 | $1.00 | $12.50 | — |
| GPT-6 Sol | `openrouter/openai/gpt-6-sol` | $2.00 | $10.00 | $0.20 | $2.50 | — |
| GPT-6 Luna | `openrouter/openai/gpt-6-luna` | $0.10 | $0.50 | $0.01 | $0.125 | — |
| DeepSeek V4.1 Flash | `openrouter/deepseek/deepseek-v4.1-flash` | $0.10 | $0.50 | $0.01 | — | — |
| GLM-5.3 | `openrouter/z-ai/glm-5.3` | $0.84 | $2.64 | $0.156 | — | — |
| Qwen3.8 Max | `dashscope/qwen3.8-max` | $2.00 | $6.00 | $0.25 | — | — |
| Qwen3.8 Flash | `dashscope/qwen3.8-flash` | $0.14 | $0.42 | — | — | — |

Claude Haiku 5.5 lists a higher price ($0.50 input, $2.50 output) for prompts
over 100K tokens. The rate card has no prompt-size tiers, so it charges the
lower price for every prompt.

Legacy models keep their rates so existing agents stay billed. The Models page
hides them by default:

| Model | Agent model id | Input | Output | Cache read | Cache write (5m) | Cache write (1h) |
|---|---|---|---|---|---|---|
| Claude Sonnet 4.5 | `anthropic/claude-sonnet-4-5`, `openrouter/anthropic/claude-sonnet-4.5` | $3.00 | $15.00 | $0.30 | $3.75 | $6.00 |
| Claude Haiku 4.5 | `anthropic/claude-haiku-4-5`, `openrouter/anthropic/claude-haiku-4.5` | $1.00 | $5.00 | $0.10 | $1.25 | $2.00 |
| Claude Opus 4.5 | `anthropic/claude-opus-4-5`, `openrouter/anthropic/claude-opus-4.5` | $5.00 | $25.00 | $0.50 | $6.25 | $10.00 |
| Qwen3 235B Instruct | `dashscope/qwen3-235b-a22b-instruct-2507` | $0.23 | $0.92 | — | — | — |
| Qwen3 235B Thinking | `dashscope/qwen3-235b-a22b-thinking-2507` | $0.23 | $2.30 | — | — | — |

A cache write whose lifetime the provider doesn't report is priced at the
5-minute rate. A dash means the rate card has no rate, so that usage is not
charged. Usage of a model with no rate is not charged at all, so add a rate to
`shadwayd/billing/metronome/catalog.json` for every model you enable. The
catalog at `GET /v1/models` is built from the same file, so a new rate shows up
there on the next deploy; give it a display name, features and ordering in
`shadwayd/internal/modelcatalog`. After changing rates, run `metronome-setup`
against each Metronome account so its rate card matches.

### 3. Register the webhooks

- **Metronome:** add a webhook to `https://<api host>/ingress/billing/metronome`
  and copy its secret to `METRONOME_WEBHOOK_SECRET`.
- **Stripe:** add an endpoint at `https://<api host>/ingress/billing/stripe`
  for `invoice.paid`, `invoice.payment_failed`, `checkout.session.completed`,
  `customer.updated`, `payment_method.attached`, `payment_method.detached`,
  `charge.dispute.created`, `charge.dispute.updated` and
  `charge.dispute.closed`.
  Copy its signing secret to `STRIPE_WEBHOOK_SECRET`.

To rotate a secret, move the old value to the matching `*_PREVIOUS_SECRET`
variable, set the new one, and remove the old one once deliveries verify.

### 4. Configure the Stripe customer portal

Allow payment method updates, and customer updates for name, email and
address. Turn off subscription cancellation and plan switching: plan changes
go through Shadway. Set `SHADWAYD_BILLING_PORTAL_CONFIGURATION_ID` to use a
configuration other than the account default.

### 5. Configure shadwayd

```sh
METRONOME_BEARER_TOKEN=...
METRONOME_WEBHOOK_SECRET=...
SHADWAYD_METRONOME_CONFIG='{
  "rate_card_id": "<rate card ID>",
  "credit_product_id": "<credit product ID>",
  "plans": {
    "sandbox":   {"credit_cents": 500},
    "developer": {"subscription_product_id": "<Developer product ID>", "credit_cents": 2500},
    "scale":     {"subscription_product_id": "<Scale product ID>", "credit_cents": 10000}
  }
}'
STRIPE_SECRET_KEY=sk_...
STRIPE_WEBHOOK_SECRET=whsec_...
SHADWAYD_BILLING_RETURN_URL=https://<dashboard>/billing
```

In a shell-sourced `.env` file, wrap the JSON in single quotes.

shadwayd refuses to start with only one provider configured. With neither,
billing is off: the billing endpoints return `capability_unavailable`, nothing
is gated, and nothing is exported.

### 6. Verify end to end in sandbox mode

With Stripe test-mode keys and a Metronome sandbox, and a test database
migrated with `make migration-apply` (see [MIGRATIONS.md](MIGRATIONS.md)), run:

```sh
cd shadwayd
set -a; . ./.env; set +a
SHADWAYD_BILLING_SANDBOX=1 SHADWAYD_TEST_DATABASE_URL=postgres://... \
  go test -v -timeout 40m -run TestBillingSandbox ./internal/service/
```

The tests refuse to run with a live Stripe key. They take about five minutes
and walk real organizations through Sandbox enrollment, a saved card, an
upgrade and its charge, usage rated in Metronome, a paid top-up, a declined
top-up, a scheduled downgrade, running out of credit, and a person's second
Sandbox organization. Metronome's rating delay decides most of the run time.

Stripe holds each new invoice as a draft for about an hour before charging
it. The tests finalize and pay the upgrade invoice themselves; in production
Stripe does it on its own.

## Operations

Check an account's cached state:

```sql
select org_id, contract_id, balance_cents, delinquent, payment_method,
       usage_blocked, synced_at, sync_error
from billing_accounts where org_id = '<org>';
```

Force a refresh:

```sql
update billing_accounts set sync_requested_at = now() where org_id = '<org>';
```

Check export health:

```sql
select state, last_error, count(*) from billing_outbox
where created_at > now() - interval '1 day' group by 1, 2;
```

Plan changes and top-ups are rows in `billing_commands` (`kind` =
`plan_change` or `topup`); the API IDs are their primary keys.

## Known limits

- Proxy bandwidth is not sold. Browser sessions don't use Steel's managed
  residential proxy; restricted runs go through Shadway's own allowlist proxy,
  which has no per-GB cost. Add a meter if you enable Steel's proxy.
- A chargeback hold is per customer, not per dispute: with two disputes open,
  winning one releases the hold. Review overlapping disputes in Stripe.
- Enterprise plans are not self-serve. The API accepts only Sandbox, Developer
  and Scale.
