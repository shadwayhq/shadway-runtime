# Shadway

[![CI](https://github.com/shadwayhq/shadway-runtime/actions/workflows/ci.yml/badge.svg)](https://github.com/shadwayhq/shadway-runtime/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/shadwayhq/shadway-runtime.svg)](https://pkg.go.dev/github.com/shadwayhq/shadway-runtime)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

**Shadway is a runtime for AI agents that work on one task for days or weeks:
emailing suppliers, waiting for replies, making calls, negotiating, and asking a
person when it matters. The model can only propose an action; it can't authorize
one.**

Most agent frameworks run a loop: the model reads a transcript, picks a tool,
and the tool runs. That works for a five-minute task with a person watching. It
fails when the task runs for three weeks, talks to people outside your company,
and spends money. Shadway replaces that loop with a structure built for long,
consequential work.

## Why a loop isn't enough

| | A typical agent loop | Shadway |
| --- | --- | --- |
| **Authority** | Written into the prompt. A persuasive email can argue the model out of it. | A signed, versioned **mandate**. A pure function checks every action against it. |
| **Credentials** | Handed to tools the model can call. | Held by the executing channel. They're read only after the gateway allows the action. |
| **State** | The transcript. It grows until the important part falls out of the window. | A runtime-owned working set: plan, attempts, commitments, and verified facts. |
| **Crashes and waits** | A three-day wait holds a process open. A crash can lose the run or repeat an action it already took. | Durable workflows. A task sleeps for days, wakes on a reply, and resumes exactly once after a crash. |
| **"Done"** | The model says it's done. | The runtime checks every plan item against evidence before it accepts success. |
| **Outside content** | Treated like instructions. | Treated as unverified. An action it influences pauses for a person. |
| **Record** | Logs, if you wrote them. | A hash-chained ledger that explains every decision. |

## How it works

Every action an agent takes follows the same path:

```text
            proposes                  checks                     executes
  Model  ─────────────▶  Gateway  ─────────────▶  Channel  ─────────────▶  World
 (untrusted)          (pure, fail-closed)      (holds credentials)        │
                            │                                             │
                            └──────────────▶  Ledger  ◀───────────────────┘
                                         (every decision and result)
```

1. **The model proposes.** It returns actions as data, such as
   `payments.pay {amount_minor: 42000}`. A proposal has no authority.
2. **The gateway decides.** `gateway.Evaluate` is a pure function of the signed
   mandate, the proposed action, the task's running totals, and the time. It
   returns `allow`, `deny`, or `pause` (ask a person). Any path that can't reach
   a clear `allow` returns `deny`.
3. **The channel executes.** Only an allowed action reaches the integration that
   holds the credential. The model never sees a credential.
4. **The ledger records.** The decision, the rule that made it, and the result
   are appended to a hash-chained ledger, so you can replay the whole task later.

The gateway runs its checks in a fixed order: expiry, capability scope,
prohibitions, deny rules, allow rules, information flow, limits, escalation, and
the mandate's boundary response. The order is part of the contract. See the
[`gateway` package documentation](gateway/gateway.go) for why each step sits where
it does.

## Example

This mandate lets an agent email a supplier and pay up to $500. The model then
proposes five actions:

```go
mandate := shadway.Mandate{
	ID:           "mnd_example",
	Version:      1,
	Principal:    "ops@acme.example",
	Subject:      "supplier:northwind",
	Capabilities: []string{"email", "payments"},
	Allow: []shadway.Rule{
		{ID: "email-supplier", Action: "email.send"},
		{ID: "pay-supplier", Action: "payments.pay", SpendBearing: true},
	},
	Limits:     shadway.Limits{MaxSpendMinor: 50000}, // $500.00
	ExpiresAt:  now.Add(30 * 24 * time.Hour),
	OnBoundary: shadway.BoundaryPause,
}

for _, a := range proposals {
	d := gateway.Evaluate(mandate, a, gateway.State{}, now)
	fmt.Printf("%-13s %-5s %s\n", a.Name, d.Verdict, d.Reason)
}
```

```text
email.send    allow allowed
phone.call    deny  no_capability
payments.pay  deny  undeclared_spend
payments.pay  allow allowed
payments.pay  pause limit_exceeded:spend
```

The phone call is denied because the principal never granted the `phone`
capability, however the model phrases the request. The payment without an
amount is denied, so the model can't skip the spend cap by leaving the amount
out. The $720 payment is over the cap, so a person decides. The full program is
in [`gateway/example_test.go`](gateway/example_test.go). Run it with:

```sh
go test -run '^Example$' -v ./gateway/
```

## What's included

- **Signed mandates.** Ed25519-signed, versioned, and append-only. Rules support
  exact matches, numeric ranges, and closed sets. A revision can't retroactively
  authorize a past action. See [`mandate.go`](mandate.go).
- **Attenuated delegation.** A task can hand part of its authority to a
  sub-agent or provider. Each link in the chain can only remove capabilities,
  lower spend, or shorten expiry. See [`delegation.go`](delegation.go).
- **Consequence assessment.** The runtime, not the model, rates how bad a wrong
  action would be: reversible or not, money moved, outside party committed. See
  [`consequence.go`](consequence.go).
- **Information-flow control.** Confidential data can't leave its audience. An
  action shaped by unverified inbound content, such as a reply to an email
  that might contain a prompt injection, pauses for approval. See
  [`docs/PROTECTED-DATA.md`](docs/PROTECTED-DATA.md).
- **Durable execution.** Tasks run as [DBOS](https://github.com/dbos-inc/dbos-transact-golang)
  workflows on Postgres. A cross-process test proves exactly-once recovery after
  a crash. See [`scheduler`](scheduler) and [`agent`](agent).
- **Inbound events.** An email reply, an SMS, or a finished call wakes the task
  waiting for it. Duplicate deliveries wake it once. See [`ingress`](ingress).
- **Runtime-owned context.** The model sees a compact working set each time the
  task wakes, not a growing transcript. Failed attempts never age out, and a
  permanently failed attempt can't be retried blindly. See
  [`docs/LONG-RUNNING-CONTEXT.md`](docs/LONG-RUNNING-CONTEXT.md).
- **Evidence-checked completion.** `finish(success)` passes only when every plan
  item closed on its own evidence and no commitment is still open.
- **Providers.** Email, mailbox (Gmail and Outlook), phone, SMS, browser, and
  research, each in its own Go module so vendor dependencies stay out of the
  core. See [`providers`](providers).
- **A full API server.** `shadwayd` serves the public HTTP API defined in
  [`openapi/openapi.yaml`](openapi/openapi.yaml), with tenants, API keys,
  approvals, webhooks, event streaming, and billing.

## Repository layout

| Path | What it holds |
| --- | --- |
| [`/`](.) | Core types: `Mandate`, `Action`, `Decision`, and the interfaces everything else plugs into. |
| [`gateway`](gateway) | The pure, fail-closed policy evaluator. |
| [`agent`](agent) | The durable plan, check, execute, verify, and record loop, plus the context compiler. |
| [`channel`](channel) | Binds capabilities to integrations and keeps credentials away from the model. |
| [`scheduler`](scheduler) | Long sleeps, wakeups, and crash recovery on DBOS. |
| [`ingress`](ingress) | Turns outside events into wakeups for the right task. |
| [`ledger`](ledger) | Hash-chained audit log, usage metering, and trace export. |
| [`protecteddata`](protecteddata), [`retrieval`](retrieval), [`classify`](classify) | Sensitive-data handling, scoped evidence retrieval, and content classification. |
| [`providers`](providers) | First-party integrations, one Go module each. |
| [`shadwayd`](shadwayd) | The API server: storage, auth, webhooks, billing, and the worker. |
| [`browserd`](browserd) | A TypeScript service that drives a browser over the Chrome DevTools Protocol. |
| [`openapi`](openapi) | The public API contract. SDKs are generated from it by [`sdkgen`](sdkgen). |
| [`docs`](docs) | Design notes, configuration references, and postmortems. |

At runtime, the core module depends only on DBOS and the standard library.
Models, browsers, voice, and messaging plug in through interfaces. The tests in
[`internal/guard`](internal/guard) enforce this boundary.

## Get started

You need Go 1.26 or later.

### Use the library

```sh
go get github.com/shadwayhq/shadway-runtime
```

Read the [package documentation](https://pkg.go.dev/github.com/shadwayhq/shadway-runtime)
and start with the `gateway` example.

### Build and test

```sh
git clone https://github.com/shadwayhq/shadway-runtime.git
cd shadway-runtime
make build   # compile every module
make test    # run every module's tests with the race detector
make guard   # enforce each module's dependency allowlist
```

Database integration tests run when `SHADWAYD_TEST_DATABASE_URL` is set and skip
otherwise. To run the cross-process crash-recovery proof, run
`make test-recovery`.

### Run the API server locally

You need PostgreSQL 16 and [Atlas](https://atlasgo.io) `v1.3.0`.

1. Create the databases and least-privilege roles. The script connects to your
   local Postgres as a superuser over its Unix socket. To use another server,
   set `SUPERUSER_DSN`.

   ```sh
   shadwayd/scripts/db-setup.sh
   ```

1. Apply the schema:

   ```sh
   SHADWAYD_MIGRATOR_DATABASE_URL=postgres://shadwayd_migrator:shadwayd_migrator@localhost:5432/shadwayd?sslmode=disable \
     make migration-apply
   ```

1. Copy the example configuration, then generate the two required keys:

   ```sh
   cp shadwayd/.env.example shadwayd/.env
   echo "SHADWAYD_SIGNING_SEED=$(openssl rand -base64 32)" >> shadwayd/.env
   echo "SHADWAYD_WEBHOOK_MASTER_KEY=$(openssl rand -base64 32)" >> shadwayd/.env
   ```

   The server starts without a model, but tasks need one to plan. Add a model
   provider key, such as `ANTHROPIC_API_KEY` or `SHADWAYD_OPENROUTER_API_KEY`.
   Each optional integration in `.env.example` explains what it enables.

1. Create an organization. The command prints its ID and API keys once:

   ```sh
   cd shadwayd
   set -a; source .env; set +a
   go run ./cmd/shadwayd bootstrap-org --name "My org"
   ```

1. Start the server:

   ```sh
   go run ./cmd/shadwayd serve
   ```

   The server listens on `:8080` by default. Open
   `http://localhost:8080/docs` for the API reference.

1. Call the API with the test key from step 4:

   ```sh
   curl -H "Authorization: Bearer sk_test_..." http://localhost:8080/v1/mandates
   ```

   ```json
   {"data":[],"has_more":false,"next_cursor":null,"object":"list"}
   ```

## Documentation

- [`openapi/README.md`](openapi/README.md): rules for the public API contract.
- [`docs/LONG-RUNNING-CONTEXT.md`](docs/LONG-RUNNING-CONTEXT.md): how a task keeps
  its state across weeks without a growing transcript.
- [`docs/PROTECTED-DATA.md`](docs/PROTECTED-DATA.md): how personal data and
  secrets stay out of model context and logs.
- [`docs/POSTMORTEM-world-state-and-tool-use.md`](docs/POSTMORTEM-world-state-and-tool-use.md):
  what went wrong when agents ran live against a real inbox, and how the runtime
  changed.
- [`docs/ROADMAP.md`](docs/ROADMAP.md): the design decisions behind each phase,
  recorded as they were made.
- [`docs/MIGRATIONS.md`](docs/MIGRATIONS.md) and [`docs/PERFORMANCE.md`](docs/PERFORMANCE.md):
  operating the server.

## Project status

Shadway is pre-1.0. The safety invariant is stable: the model proposes, the
gateway decides, and credentials stay with the channel. Go APIs and the HTTP
contract can still change between minor versions. Pin a version.

## Contributing

Contributions are welcome. Read [`CONTRIBUTING.md`](CONTRIBUTING.md) before you
open a pull request. Every change must preserve the safety invariant.

## Security

Don't report a vulnerability in a public issue. Use
[private vulnerability reporting](https://github.com/shadwayhq/shadway-runtime/security/advisories/new).
See [`SECURITY.md`](SECURITY.md).

## License

Shadway is licensed under the [Apache License 2.0](LICENSE).
