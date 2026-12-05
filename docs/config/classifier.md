# Classifier configuration

The classifier decides whether a browser step (and, as it is wired in, a
message) runs on its own, asks a person first, or is blocked. A fast
decision model answers typed questions; a general model is the fallback; a
deterministic decision table has the last word and can only move toward
asking. See `classify/` (table) and `shadwayd/internal/judge/` (judges).

## Drop-in keys

Nothing here is required. With no key set:

- the process starts normally;
- each judgment is recorded with `failure: "not_configured"` and the startup
  log says `classifier: not_configured`;
- browser steps are classified by the deterministic rules that ran before the
  classifier existed, so turning it off is never less safe than before.

With only a general model available (an `ANTHROPIC_API_KEY` or other model
key that serves `SHADWAYD_BROWSER_MODEL`), that model answers the questions as
the fallback. With `SHADWAYD_TYPESAFE_API_KEY` set, the decision model answers
first and the fallback is used when it is unsure, errors, is rate limited or
its breaker is open, or the text is not English. When both fail, the step
asks a person.

No page text sent to a judge contains a typed value, a credential, or a query
string.

## What is judged

- **Browser steps** that leave the fast path (see `classify.FastPath`): effect
  class and "is this part of the job". Pay, agree, delete and send ask unless
  the mandate covers the class.
- **Outward messages** (any action with an audience and free text): per
  sentence, its kind and which staged assertion or public/internal evidence
  backs it, plus "does it commit us" and "does it reveal something". Recorded on
  the action at compile; a promise, disclosure, unbacked fact, unsure answer or
  failed judgment pauses the action (`requirements:message_*`). Text labelled
  above public is never sent; it pauses as `restricted_text`.
- **SMS replies**: after the reply patterns pass, the same four checks (poses as
  a person, sensitive details to an unverified sender, intake commits, unbacked
  follow-up) are asked of the judge. A configured judge that fails refuses the
  reply as `sms_reply_unchecked`.

Turning on a general-model key alone turns on the fallback judge for all
three. Set `SHADWAYD_CLASSIFIER_FALLBACK=false` to keep the deterministic
behavior until thresholds are tuned.

## Variables

| Name | Purpose | Secret | Default | Example | Where to get it |
|---|---|---|---|---|---|
| `SHADWAYD_TYPESAFE_API_KEY` | Enables the decision-model judge. | Yes | unset (off) | `ts_live_...` | TypeSafe dashboard (console.typesafe.ai), API keys |
| `SHADWAYD_TYPESAFE_BASE_URL` | Decision API host. | No | `https://api.typesafe.ai` | `https://api.typesafe.ai` | Only change for a proxy or test server |
| `SHADWAYD_TYPESAFE_MODEL` | Decision model alias. The answering version is recorded on each judgment and keys the cache. | No | `jev-latest` | `jev-latest` | TypeSafe model list |
| `SHADWAYD_TYPESAFE_TIMEOUT` | Per-call timeout (Go duration). A slower answer falls back. | No | `1500ms` | `800ms` | Tune against the ≤600 ms p95 SLO |
| `SHADWAYD_CLASSIFIER_FALLBACK` | Use a general model as the fallback judge. | No | `true` | `false` | — |
| `SHADWAYD_CLASSIFIER_FALLBACK_MODEL` | Qualified `vendor/model` id of the fallback. The model must be allowed tools; for OpenRouter, list it with `tools` in `SHADWAYD_OPENROUTER_MODEL_FEATURES`. Otherwise the judge uses `SHADWAYD_BROWSER_MODEL`. | No | `openrouter/anthropic/claude-haiku-5.5` | `anthropic/claude-haiku-5-5` | Any model the model registry serves |
| `SHADWAYD_CLASSIFIER_MIN_CONFIDENCE` | Below this, a decision-model answer is re-asked of the fallback. | No | `0.6` | `0.7` | Set offline from `evals/classifier` |
| `SHADWAYD_CLASSIFIER_MIN_YES_NO_CONFIDENCE` | Below this derived confidence (`\|p-0.5\|*2`), a decision-model yes/no answer is re-asked of the fallback. | No | `0.3` | `0.4` | Set offline from `evals/classifier` |
| `SHADWAYD_CLASSIFIER_MIN_CONFIDENCE_LOW_RISK` | Least confidence for a judged navigate/dismiss/fill/sign-in step to run. Can only tighten the shipped `0.6`. | No | `0.6` | `0.7` | `evals/classifier` |
| `SHADWAYD_CLASSIFIER_MIN_CONFIDENCE_MODERATE` | Least confidence for a judged reversible change to run. Can only tighten the shipped `0.75`. | No | `0.75` | `0.8` | `evals/classifier` |
| `SHADWAYD_CLASSIFIER_MIN_ON_TASK` | Least probability a step belongs to the job before it runs. Can only tighten the shipped `0.5`. | No | `0.5` | `0.6` | `evals/classifier` |
| `SHADWAYD_CLASSIFIER_CACHE_SIZE` | In-process verdict cache entries (`0` disables). | No | `10000` | `50000` | — |
| `SHADWAYD_CLASSIFIER_CACHE_TTL` | Verdict cache entry lifetime. | No | `24h` | `6h` | — |

The decision-model judge goes through the same compute admission (per-org
rate, tenant identity required) and provider circuit breaker
(`SHADWAYD_PROVIDER_BREAKER_*`) as every model call, keyed as vendor
`typesafe`.

## Infrastructure

Add `SHADWAYD_TYPESAFE_API_KEY` as a secret to the worker service (browser runs
execute there). The other variables are optional tuning.
