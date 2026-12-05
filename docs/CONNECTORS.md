# Connectors

A connector links Shadway to a business app so actions and automations can
read and write it. This document says how the pieces fit and how to add one.
Configuration (env vars, app registrations, scopes) is in
[`docs/config/connectors.md`](config/connectors.md).

## Pieces

| Where | What |
|---|---|
| `shadwayd/internal/connectors` | The port: `Registry`, `Connector` (`Manifest`, `Metadata`, `Do`, `Verify`), `Request`/`Response`/`Observation`, the closed error `Code`s, `Once` (the idempotency floor), optional `Poller`/`Subscriber`/`Tester`. |
| `connectors/rest` | HTTP client: retry rule, Retry-After, per-connection gates, pagination, status mapping. |
| `connectors/oauth` | PKCE, signed state, exchange, refresh, the bearer transport. |
| `connectors/broker` | The auth broker proxy transport (Composio). |
| `connectors/webhook` | Signature and shared-secret helpers. |
| `connectors/tabular` | Shared row logic for spreadsheet connectors. |
| `connectors/msgraph`, `connectors/google` | Vendor-family layers (sign-in, error maps, push subscriptions). |
| `connectors/<app>` | One package per app: manifest plus adapter. |
| `connectors/comingsoon` | Catalog listings for apps not built yet. |
| `connectors/builtin` | Composes the registry. |
| `connectors/connectortest` | The conformance suite. |
| `shadwayd/internal/connections` | The Connection resource: catalog, connect flow, sealed credentials, `Open` for the executing path, tests, trigger watches. |

Runtime rules every connector inherits:

- **Credentials never leave `connections`.** `Open` returns a
  `connectors.Connection` whose HTTP client attaches (and refreshes) the token
  or relays through the broker. It is opened only by the executing path after
  an Allow verdict and by the builder's metadata reads. It renders redacted.
- **Every write goes through `connectors.Once`**: an atomic claim per
  (connection, idempotency key), the declared probe for an interrupted attempt,
  and `unknown_outcome` (never a blind retry) when the outcome cannot be known.
- **Errors are the closed set** `bad_input | not_found | rejected |
  unavailable | unknown_outcome` with a plain-language message. Vendor text
  stays in the wrapped cause for logs.
- **Triggers always poll.** A webhook only nudges the poll, so a missed or
  duplicated delivery changes latency, not results. Events are deduped per
  (watch, event key) in `connector_events`.

## Adding a connector

Definition of done: the manifest, recorded fixtures, `connectortest` passing,
one starter template, the logo domain, and the status flipped to `available`.

1. **Package.** Create `shadwayd/internal/connectors/<app>` (move the listing
   out of `comingsoon` if it is there). Export `ID`, `New(options)`, and a
   type implementing `connectors.Connector` — plus `Poller` if it has
   triggers, `Subscriber` if the vendor pushes, `Tester` for a live check.
2. **Manifest.** Fill every field (`Manifest.Validate` enforces this):
   - identity: `id` (snake_case), `name`, `domain` (the logo.dev domain),
     `description`, `status`;
   - `auth`: `oauth2` (authorize/token URLs, scopes with plain-language
     purposes, `admin_consent`, PKCE) or `api_token`/`basic` with guided-form
     fields; a `broker` toolkit if the auth broker can stand in;
   - `scopes`: account pickers (company → project);
   - `metadata`: static, endpoint or OpenAPI, and whether custom fields exist;
   - `objects`: operations, fields with types and **input roles**
     (`recipient`, `amount`, `currency`, `record`, `free_text`, `sensitive`,
     `none`) — the classifier reads these;
   - `idempotency` per object with notes; `verify` per write;
   - `triggers` with the poll cursor (and webhook subscribe/verify/renewal);
   - `limits`, `errors` (every closed code reachable), `templates` (opaque
     graph JSON the recipe runtime validates).
3. **Adapter.** Use `rest.Client` with the vendor's `MapError`; route every
   write through `connectors.Once` with an authoritative probe where the
   vendor lets you look the effect up; mark non-repeatable PUTs `Unsafe`.
   Per-app code should be limited to request quirks, unusual pagination and
   metadata parsing.
4. **Fixtures.** Write an `httptest` fake of the vendor API (see
   `msgraph/graphtest`, `google/googletest`) using response shapes recorded
   from the vendor, counting effects and able to inject failures. No test
   touches the network.
5. **Conformance.** Add `<app>_test.go` calling `connectortest.Run` with a
   case for every declared object operation, error fixtures for at least
   `not_found`, `rejected` and `unavailable` (and `unknown_outcome` for a
   lost write), metadata scopes, and a change per trigger.
6. **Register.** Add it to `builtin.adapters`; the catalog test counts apps.
7. **Configure.** Add any env vars to `docs/config/connectors.md` and wire
   them through `config.ConnectorsConfig` → `builtin.Options`.
8. **Flip the status** to `available` (or `beta`).

## Idempotency strategies in use

| Connector | Write | Strategy |
|---|---|---|
| Excel, Google Sheets | add row | marker column (`Shadway ID`) looked up before appending; store-claimed without one |
| Excel, Google Sheets | update row | natural |
| SharePoint & OneDrive | create folder | natural (name conflict returns the folder) |
| SharePoint & OneDrive | upload | folder + name looked up; adopted only at the uploaded size |
| SharePoint & OneDrive, Drive | move/rename, share | natural |
| Drive | create file/folder | `appProperties.shadway_marker` looked up before creating |
| Outlook | send | extended-property marker searched across folders |
| Outlook | create event | Graph `transactionId` (vendor dedupes) |
| Gmail | send | key-derived `Message-ID` searched with `rfc822msgid:` |
| Gmail | label, create label | natural |
| Google Calendar | create event | key-derived event id (vendor refuses duplicates) |

## Relationship to the mailbox capability

The mailbox capability (`providers/mailbox`, bound in `internal/mailboxbind`)
is an agent's inbox during a job: send, reply, and inbound replies that wake
the job. The Outlook and Gmail connectors are recipe nodes and automation
triggers. They are independent; a workspace may connect the same account to
both. Broker auth configs for `gmail` and `outlook` are shared between them.

## Triggers and watches

`connections.Watches` owns the trigger runtime: `Watch(connection, trigger,
params)` takes a baseline cursor and subscribes for pushes when possible;
`PollDue` and `RenewDue` run from the worker loop; `POST
/ingress/connectors/{hook}` authenticates a delivery through the connector's
`Accept` and nudges the poll. The automation runtime calls `Watch`/`Unwatch`
and consumes `connector_events`.
