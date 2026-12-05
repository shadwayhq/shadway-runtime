# Needs you: decisions a job asks a person

Status: in progress on `feat/needs-you`. Design: the "Needs you", "Question
email", "Answer page", "Texts" and "Outside person" boards on the dashboard
redesign canvas.

## Goals

- A job asks a person a structured question and keeps working while it waits.
- One answer, from any channel (app, email link, email reply, text), settles
  the question exactly once and reaches the job exactly once.
- Nothing is lost on a crash, a retry, a duplicate webhook, or a link scanner.
- Lists and counts stay index-backed as workspaces grow.
- A job's email goes out from the inbox of the person who started it, never a
  teammate's.

## 1. Sender: the starter's inbox

- The mailbox a job sends from is the one its signed mandate grants as a
  source (the inbox the person saw on the card before Start). Mandates without
  that grant (API-created) use the newest active inbox the mandate's creator
  connected. No other inbox is ever selected.
- The choice is pinned on first load (`task_resource_pins`) and never moves.
  A disconnected inbox makes sends unavailable; the job raises a reconnect
  question instead of switching inboxes.
- A job holding an inbox gets the mailbox send tools and not `email.send`, so
  the model has one way to send. Without an inbox it gets `email.send` from
  the workspace's platform sender.
- Replies wake a job only when they arrive in the job's pinned inbox
  (`account:` correlation must match the pin).
- Ownership comes from `connected_by` (sign-in id) joined through
  `federated_users` to the actor that created the mandate.

## 2. Decisions

### Shape

```
prompt: {
  headline   string  (<= 160)   "Priya Raman can only do Oct 20. Book it?"
  why        string  (<= 600)   context paragraph
  facts      [{label, value}]   (<= 6) rows for the answer page
  choices    [{id, label (<= 80), detail (<= 160), value?, suggested?, warning?}]  2..4, at most one suggested
  other      bool               free text allowed (default true)
  next       string  (<= 200)   what Shadway does after the answer
  due_at     time?              when an answer stops being useful
}
answer: {choice_id? | text?, note?, channel, answered_by, answered_at}
```

### Storage

Decisions are rows in `approvals` so routing, escalation, notification
preferences, the daily digest and the event stream apply unchanged.

- New column `kind text not null default 'action'` with check
  (`action` | `input` | `decision`); backfilled from metadata. Lists filter on
  it instead of parsing metadata.
- New columns `prompt jsonb` and `answer jsonb`, validated in Go and with
  check constraints on shape (`jsonb_typeof`).
- `correlation text` unique per task: the continuation key (`decision:<id>`).
- Partial index `(org_id, mode, requested_at desc, id) where status =
  'pending'` serves the list and the count.

### Asking (agent loop)

- The planner offers an `ask` tool. It is collected into `Plan.Asks`, not a
  directive, so the same turn can also act and continue.
- The loop creates each ask in a DBOS step through the existing notifier, with
  an idempotency key derived from (task, wake, index), so replay never asks
  twice. The step returns the decision id.
- The loop opens a `decision` continuation with correlation `decision:<id>`.
- Guards: at most 3 open decisions per job; an ask whose headline matches an
  open decision is folded into it; the compiler lists open decisions so the
  model sees what it already asked.

### Answering

- One storage transaction: compare-and-set `status = 'pending'` to
  `approved`, write `answer`, append the `approval.resolved` event, and insert
  a wake row (`workflow_wakes`). A second answer finds no pending row and
  returns `already_answered` with who and how.
- The wake dispatcher delivers to `agent.AwaitTopic(task)` with message id
  `decision:<id>`, retrying until DBOS accepts it. DBOS buffers it if the job
  is busy; the message id makes duplicates no-ops.
- The loop satisfies only the continuation whose correlation matches, records
  the answer in history, and the planner reads it like any other event.
- Expiry: the route's no-answer rule escalates to the backup first. Final
  expiry resolves the row as `expired` and wakes the job the same way, so it
  can proceed on its own judgment.
- A job reaching a terminal state cancels its open decisions in the same
  transaction that ends it.

## 3. Answering outside the app

### Links

- Token = base64url(decision id, recipient, expiry, nonce) + Ed25519
  signature from the deployment signing seed. `decision_links` stores the
  nonce hash, recipient, channel, used_at.
- GET renders a confirm page and never answers (link scanners prefetch). POST
  with the token answers and marks the link used, in the answer transaction.
- Links expire at the decision's due time or 7 days, whichever is first.

### Email replies

- Each question email sets Reply-To `q-<token-id>@reply.shadway.com`
  (Resend receiving on that subdomain). The inbound webhook is verified (svix),
  the sender must equal the link's recipient, and DKIM/SPF must pass.
- The first non-quoted line is parsed: a choice number, or free text.

### Texts

- The question text numbers the choices. A reply from the recipient's number
  answers that person's oldest open decision sent by text on that conversation.
- Needs Telnyx funded and 10DLC registered.

## 4. Delivery

- Email from `notifications@shadway.com`, rendered to the Question email board.
- The daily digest lists open decisions alongside approvals.

## Order of work

1. Sender ownership (section 1).
2. Decision storage, `ask`, continuation, answer -> wake, list and count API.
3. Links, answer page, question email.
4. Email reply and text reply.
5. Dashboard: Needs you screen, answer page, badge.
6. Outside-person questions. Their email says plainly that Shadway's AI agent
   is asking on the workspace's behalf, and closes with one line on what
   Shadway is and a link to shadway.com. Emails to the workspace's own people
   carry none of that.

Slack, Teams and a native phone app are separate projects.
