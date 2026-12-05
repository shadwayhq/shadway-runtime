# Performance configuration

Environment variables added by the performance foundation track. None of them
is a secret. Every one has a safe default, so a deployment that sets nothing
keeps working; the defaults are sized for a dedicated worker process.

## Operation runner

The operation runner drives durable operations (browser runs, live calls, child
jobs) on the worker. It only runs where `SHADWAYD_RUN_MODE` is `worker` or `both`.

| Variable | What it does | Secret | Default | Example |
|---|---|---|---|---|
| `SHADWAYD_OPERATION_CONCURRENCY` | Most operations one worker process drives at once. Each holds a goroutine and a lease heartbeat, not a pooled database connection, so size it by worker CPU and vendor session limits. | no | `32` | `64` |
| `SHADWAYD_OPERATION_ORG_CAP` | Most in-flight operations one workspace (per live/test mode) may hold across the whole fleet. Keeps one tenant's backlog from taking every slot. `0` disables the cap. | no | `16` | `8` |

The cap is enforced in the lease claim itself, under a transaction-scoped
advisory lock, so it holds across any number of workers. Queued work is claimed
round-robin across workspaces rather than oldest-first.

## Event and thread streams

No new variables. Each process that serves the API holds one extra database
connection that `LISTEN`s on `event_appended` and `thread_changed` (sent by the
triggers in migration `0091_stream_notify.sql`) and wakes the open streams it
serves. Streams re-read on a 15 second backstop in case a notification is lost;
if the listener cannot connect at boot, streams fall back to polling every
second. The existing `SHADWAYD_SSE_MAX_CONNS_*` caps are unchanged.

## Database pools

See [../PERFORMANCE.md](../PERFORMANCE.md#database-connection-budget) for how to
size these against `max_connections`, rolling deploys included.

| Variable | What it does | Secret | Default | Example |
|---|---|---|---|---|
| `SHADWAYD_DB_MAX_CONNS` | App pool size per process (existing). | no | `8` | `22` |
| `SHADWAYD_SYSTEM_DB_MAX_CONNS` | DBOS system pool size per worker process (existing). | no | `8` | `16` |
| `SHADWAYD_DB_MIN_CONNS` | App connections kept open while idle. Must not exceed the app pool size. | no | `1` | `2` |
| `SHADWAYD_DB_MAX_CONN_IDLE_TIME` | Close app and DBOS connections idle longer than this (Go duration). | no | `5m` | `2m` |
| `SHADWAYD_DB_MAX_CONN_LIFETIME` | Recycle app and DBOS connections after this long (Go duration). | no | `1h` | `30m` |
| `SHADWAYD_DB_CONNECTION_BUDGET` | Most connections one process may hold across every pool and listener; boot fails if the configuration needs more. `0` skips the check. | no | `0` | `55` |

## Run modes

`SHADWAYD_RUN_MODE` (existing) now supports a split deployment. Nothing new is
secret.

| Value | Serves HTTP | Runs the durable worker | Needs `SHADWAYD_SYSTEM_DATABASE_URL` |
|---|---|---|---|
| `both` (default) | yes | yes | yes |
| `api` | yes | no | no — an API-only process never connects to the DBOS database |
| `worker` | probes only (`/healthz`, `/readyz`) | yes | yes |

In a split deployment run at least one `worker` next to the `api` instances,
all on the same application database and the same `SHADWAYD_APP_VERSION`,
`SHADWAYD_SIGNING_SEED` and `SHADWAYD_WEBHOOK_MASTER_KEY`. See
[../PERFORMANCE.md](../PERFORMANCE.md#split-api-and-worker) for how the halves
reach each other and the one current gap (live phone in-call actions).

## Async webhook ingress

| Variable | What it does | Secret | Default | Example |
|---|---|---|---|---|
| `SHADWAYD_INGRESS_ASYNC` | The webhook edge answers 200 as soon as a verified delivery is held in the `ingress_inbox` table, and workers route it. `false` routes every delivery inline, as before; workers keep draining anything already held. | no | `true` | `false` |
| `SHADWAYD_INGRESS_DRAIN_CONCURRENCY` | Held deliveries one worker routes at once. | no | `8` | `16` |
| `SHADWAYD_INGRESS_ORG_RPS` | Deliveries per second one worker routes for a single organization; a burst over it is postponed, not failed, so other tenants' deliveries are routed in between. `0` disables it. It sits behind the existing per-provider edge shield `SHADWAYD_INGRESS_PROVIDER_RPS`. | no | `50` | `20` |
