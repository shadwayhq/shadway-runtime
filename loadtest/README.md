# Load tests

Two layers, both aimed at the targets in [docs/PERFORMANCE.md](../docs/PERFORMANCE.md):

- **Go benchmarks** for the hot pure paths. They run anywhere, need no
  database, and catch a regression in the code itself.
- **k6 scenarios** in [`k6/`](k6) for the system under load: the edge, the
  database, the streams. They run against a deployed environment.

## Go benchmarks

```sh
make bench                     # every module, short run
make bench BENCHTIME=5s        # longer, steadier numbers
cd shadwayd && GOWORK=off go test -run '^$' -bench . ./internal/wakehub/
```

| Benchmark | Package | What it guards |
|---|---|---|
| `BenchmarkEvaluate` | `gateway` | One deterministic gateway decision (classifier fast path budget: 5 ms). |
| `BenchmarkAssessConsequence` | root `shadway` | Consequence assessment on every proposed action. |
| `BenchmarkVerify` | `shadwayd/internal/mandatecache` | Mandate decode and signature check, uncached against a cache hit. |
| `BenchmarkFanOut` | `shadwayd/internal/wakehub` | One notification reaching 1, 100 and 1,000 stream subscribers. |
| `BenchmarkStreamFanOut` | `shadwayd/internal/api/sse` | An event reaching 1, 50 and 200 open HTTP event streams end to end. |

Compare runs with `benchstat` (`go install golang.org/x/perf/cmd/benchstat@latest`):

```sh
make bench BENCHTIME=2s > old.txt   # on the base branch
make bench BENCHTIME=2s > new.txt   # on your branch
benchstat old.txt new.txt
```

## k6 scenarios

| Script | Scenario | Target |
|---|---|---|
| [`webhook_burst.js`](k6/webhook_burst.js) | 1,000 signed webhook deliveries, 100 at a time | Webhook ingest → 200, p95 ≤ 150 ms |
| [`sse_fanout.js`](k6/sse_fanout.js) | 1,000 open workspace event streams while jobs are created | SSE event latency, p95 ≤ 1 s |
| [`firings.js`](k6/firings.js) | 5,000 firings per hour | Placeholder until standing jobs exist; passes by skipping |

Each script lists its required environment at the top. A failed threshold makes
k6 exit non-zero.

```sh
k6 run -e BASE_URL=https://api.staging.shadway.com \
       -e EMAIL_WEBHOOK_SECRET=whsec_... \
       loadtest/k6/webhook_burst.js

# SSE needs k6 built with the xk6-sse extension:
xk6 build --with github.com/phymbert/xk6-sse
./k6 run -e BASE_URL=... -e API_KEY=sk_test_... -e AGENT_ID=agt_... \
         loadtest/k6/sse_fanout.js
```

Use a dedicated test-mode workspace. The webhook burst's deliveries match no
send, so they are recorded as orphans and wake nothing; the SSE driver creates
real test-mode jobs.

### Running against staging

The targets are meant to hold at 10× current production load with staging
sized like production. Size the instance's `max_connections` for the load
generator's extra streams first (see the connection budget in
docs/PERFORMANCE.md): 1,000 SSE streams hold no database connection each, but
the per-org stream cap (`SHADWAYD_SSE_MAX_CONNS_PER_ORG`, default 200) and the
per-key cap (`SHADWAYD_SSE_MAX_CONNS_PER_KEY`, default 50) must be raised for
the load-test workspace, or the extra streams are refused with 429.

These scenarios are not in CI yet. The plan is a nightly run against staging
where a failed threshold fails the run.
