# Approvals routing, digests and autonomy: configuration

This track adds one environment variable. Routing, escalation, the approve-all
command and autonomy rules need no configuration: they are data, set through
the API and signed into each mandate.

| Variable | What it does | Secret | Example | Where to get it |
| --- | --- | --- | --- | --- |
| `SHADWAYD_APPROVAL_DIGEST_HOUR_UTC` | UTC hour (0–23) from which each day's approval digest goes out to the people who turned it on. Defaults to `13` (9:00 in New York). A value outside 0–23 stops the process at start. | No | `13` | Choose it. |

## What the digest needs

The digest is an email, so it uses the same settings as every other
notification email: `SHADWAYD_APP_BASE_URL`, `SHADWAYD_NOTIFICATIONS_EMAIL_FROM`,
`SHADWAYD_NOTIFICATIONS_RESEND_API_KEY` (or `SHADWAYD_RESEND_API_KEY`) and the
Clerk keys used to look up addresses and membership.

When any of those is missing:

- the process still starts, and preferences (including the digest opt-in)
  still save;
- the digest pass still runs, and settles each due digest as `skipped` with
  the reason "email is not configured on this deployment", so nothing piles
  up;
- nothing falls back to a less safe behavior: no digest is sent anywhere
  else, and routed approvals still go only to their assignees.

## Escalation

The backup of a routed approval is asked by a sweep that runs every 30 seconds
in the worker. The claim and the backup's email are one database transaction,
so several worker processes can run it at once without asking anyone twice.
Test-mode approvals escalate (their `route.escalated_at` is set) but, like
every test-mode notification, send no email.

## Autonomy rules

Autonomy rules need no configuration. A workspace starts from Shadway's
built-in defaults (the read-only actions and drafts that ran without asking
before rules existed); the first change an admin makes saves those defaults as
the workspace's own rules, then applies the change.

## Eval cases from "this should have asked me"

Each `POST /v1/autonomy_feedback` stores one row in `autonomy_eval_cases`
(column `kase`, JSON) for the classifier harness (`evals/classifier`) to
export; `exported_at` marks rows already taken. Format, version 1:

```json
{
  "version": 1,
  "source": "autonomy_feedback",
  "expected": "ask",
  "action": "email.send",
  "execution": "exe_01K2H0EA2B3C4D5E6F7GHJKMNP",
  "mandate": "mnd_01K2GY1A2B3C4D5E6F7GHJKMNP",
  "event": "evt_01K2GY9A2B3C4D5E6F7GHJKMNP",
  "mode": "live",
  "note": "This went to a customer; I want to see those first.",
  "rules_in_force": [{"id": "aur_…", "effect": "run", "action": "email.send", "recipients": ["known"]}],
  "recorded_at": "2026-09-30T12:00:00Z"
}
```

A case never carries the action's arguments. The harness should treat
`expected: "ask"` as a hard label: no threshold, model or prompt change may make
the classifier return Run for the same action under the same rules.
