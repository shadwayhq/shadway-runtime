# Performance

This is where Shadway's performance targets, capacity knobs and load tests are
written down. The environment variables themselves are listed in
[config/performance.md](config/performance.md).

## Targets (p95)

Load tests enforce these (see [`loadtest/`](../loadtest)). A target is met when
it holds at 10× current production load in staging.

| Path | Target |
|---|---|
| Classifier, deterministic fast path | ≤ 5 ms |
| Classifier, model judge call | ≤ 600 ms |
| Classifier, LLM fallback | ≤ 4 s |
| Webhook ingest → 200 | ≤ 150 ms |
| Webhook ingest → firing started | ≤ 5 s |
| Schedule jitter | ≤ 60 s |
| Approval decision → effect resumes | ≤ 2 s |
| SSE event latency | ≤ 1 s |
| Dashboard API reads | ≤ 300 ms |
| Browser step overhead added by classification | ≤ 150 ms |

## Database connection budget

Every connection a process opens counts against the database server's
`max_connections`. The app database and the DBOS system database usually live on
the same server, so they share one budget. Postgres also reserves a few slots
for superusers (`superuser_reserved_connections`, 3 by default) and Cloud SQL
reserves some for itself, so leave room for them and for an operator's `psql`.

### What one process holds

`config.Config.ConnectionsPerProcess()` is the single place this is counted, and
a test keeps it in step with what the code opens.

| Connection | Size | api | worker | both |
|---|---|---|---|---|
| App pool | `SHADWAYD_DB_MAX_CONNS` (default 8) | ✓ | ✓ | ✓ |
| Protected-data pool | fixed 4 | ✓ | ✓ | ✓ |
| Stream listener (`LISTEN event_appended, thread_changed, thread_event`) | 1 | ✓ | | ✓ |
| DBOS system pool (includes DBOS's own listener) | `SHADWAYD_SYSTEM_DB_MAX_CONNS` (default 8) | | ✓ | ✓ |
| DBOS readiness probe | 1 | | ✓ | ✓ |
| Admission wake listener (`LISTEN admission_*`) | 1 | | ✓ | ✓ |
| Control listener (`LISTEN workflow_wake_requested, mandate_start_requested, operation_kick`) | 1 | | ✓ | ✓ |
| **Total with defaults** | | **13** | **23** | **24** |

When the protected-data database is a separate server
(`SHADWAYD_PROTECTED_DATABASE_URL`), its 4 connections count against that
server instead.

### Sizing for rolling deploys

A rolling deploy briefly runs the old and the new revision side by side, and a
blue/green drain (see [ADMISSION-DEPLOY.md](ADMISSION-DEPLOY.md)) keeps an
old-version worker alive until its workflows finish. So the budget is:

```
max_connections ≥ reserved
                + Σ over services (max_instances + surge_instances) × ConnectionsPerProcess
                + drain_workers × ConnectionsPerProcess(worker)
```

Worked example, the defaults on a small instance (`max_connections = 50`): one
`both` service with one instance and one surge instance holds 2 × 24 = 48.

Worked example, a split deployment on a dedicated-core instance
(`max_connections = 400`, 10 reserved):

| Service | Instances + surge | Settings | Per process | Total |
|---|---|---|---|---|
| `api` | 6 + 2 | `SHADWAYD_DB_MAX_CONNS=22` | 27 | 216 |
| `worker` | 2 + 1 | `SHADWAYD_DB_MAX_CONNS=32`, `SHADWAYD_SYSTEM_DB_MAX_CONNS=16` | 55 | 165 |
| drain worker | 0 (only during a version drain) | — | — | — |

That is 391 of 400, which leaves no room for a drain worker, so either run the
drain worker in place of the worker surge instance or lower the API pool. Set
`SHADWAYD_DB_CONNECTION_BUDGET` to each service's per-process share (27 and 55
here) so a later change to a pool size that breaks the arithmetic fails at boot
instead of as connection errors in the middle of the next deploy.

When Cloud SQL managed connection pooling fronts the database, the budget above
is the pooler's client-side limit, and the server-side pool is sized by the
pooler. The app's pools still bound how much of it one process may take.

### Pool behaviour

- `SHADWAYD_DB_MIN_CONNS` (default 1) keeps warm app connections, so the first
  request after a quiet stretch does not pay a TLS and auth handshake.
- `SHADWAYD_DB_MAX_CONN_IDLE_TIME` (default 5m) returns idle connections to the
  server, so an instance that scaled down its traffic gives its budget back.
- `SHADWAYD_DB_MAX_CONN_LIFETIME` (default 1h) recycles connections, so a
  failover or pooler restart is picked up without a redeploy. pgx jitters the
  expiry, so connections do not all reconnect at once.

The DBOS pool uses the same idle and lifetime settings.

## Where the hot paths spend

- **Operation runner.** A worker drives up to `SHADWAYD_OPERATION_CONCURRENCY`
  operations at once. One workspace holds at most `SHADWAYD_OPERATION_ORG_CAP`
  of them across the fleet, and queued work is claimed round-robin across
  workspaces. A driven operation holds a goroutine, not a pooled connection,
  so concurrency above the app pool size is expected.
- **Authority checks.** The browser task guard and the effect authorizer read a
  small head row per check and take the signed mandate from an in-process cache
  of verified versions. A pause, cancel or amendment is seen on the next check.
- **Streams.** Event and thread streams wake on `NOTIFY` and keep a 15s backstop
  poll. Without a listener they poll every second.
- **Webhook ingest.** The edge verifies the signature, inserts the translated
  event into `ingress_inbox` and answers 200; that one insert is the whole
  synchronous cost. Workers drain the inbox in parallel through the unchanged
  ingress pipeline (dedupe claim, correlation, recording, wake), retrying a
  failed route with backoff, since the vendor stops retrying at the 200. A
  per-organization rate spreads one tenant's burst so others are not queued
  behind it. An event carrying artifact content that cannot be stored as
  JSON is routed inline, as before.

## Split API and worker

`SHADWAYD_RUN_MODE=api` and `=worker` run the two halves as separate services,
so the API can autoscale on requests while workers stay warm. `both` (the
default) is unchanged: it makes every call below in-process.

An API-only process has no DBOS runtime and never connects to the DBOS
database. Everything it used to hand the worker in-process goes through the
application database instead, as a durable record plus a `NOTIFY`, and a
worker's control listener acts on it:

| What | Durable record | Fast signal | Worker backstop |
|---|---|---|---|
| Start a new or resumed run | the committed `created` task | `mandate_start_requested` | created-run reconciler, every 15s |
| Deliver a decision, an input, or a routed webhook to a waiting run | a `workflow_wakes` row (same idempotency key DBOS uses) | `workflow_wake_requested` (insert trigger) | due-wake sweep, every 5s |
| Resume an operation after an answered need | the answered need row | `operation_kick` | the runners' own sweeps |
| Lease a queued loop operation (a browser run, an app action) | the leasable `operations` row | `operation_kick` `sweep` (insert/update trigger) | the runner's sweep, every 5s |
| Hand a settled or parked operation's result to its parent | an `operation_events` row with `parent_wake` | `operation_kick` `wakes` (insert trigger) | the runner's wake delivery, every 5s |
| Route a verified webhook delivery | an `ingress_inbox` row | `ingress_inbox_ready` (insert trigger) | inbox sweep, every 5s |
| Stream a reply to a thread stream on another API instance | the saved thread (snapshot on version change) | `thread_event` (relayed text, status, done) | the stream's 15s backstop poll |

A wake whose workflow DBOS does not know is retried with backoff for about
25 minutes (a webhook can race its run's start) and then dropped with a
warning. Any other delivery failure, such as the DBOS database being down,
retries until it succeeds.

**Known gap.** Retell's synchronous in-call action hook
(`POST /ingress/phone/action`) runs the action on the invocation runtime, which
lives with the worker, so an `api` instance does not mount it. Route live-call
phone traffic to a `both` instance until the invocation dispatch moves behind
the same outbox.
