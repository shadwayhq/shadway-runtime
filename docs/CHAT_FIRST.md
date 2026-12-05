# Chat first: type what you want, Shadway gets to work

Status: in progress, 2026-10-07. Done: R1–R8, R9 in the chat, D1–D4, SDKs
regenerated. Questions no longer pause the job (Needs you merged in). Not
built: a job proposing a rule on its own (`rules.propose`). Not tested live:
D4, until Telnyx is funded. A signed-in click-through against a local
runtime passed on 2026-10-07 (start from a message, rule from the chat,
Add rule, Rules page) and found four bugs, all fixed.
Branches: runtime `feat/chat-first` (off
`feat/actions-model`), dashboard `feat/chat-first` (off `feat/actions-ui`),
SDKs regenerated on `feat/chat-first`. Design: the Job3, Job3-details,
Job-start, Job-stuck and Onb3 boards on the dashboard redesign canvas.

## Why

Talking to Shadway should feel like talking to Claude or ChatGPT. Today it
behaves like a form. A message produces a hidden draft, the draft waits until
every open question is answered, and then it waits for a second Start press.
A test chat on production (thread `thr_W9Y2Z69Y3FQ3EGXGNXP0CJ04YM`) shows the
failure. Shadway saved a draft four times and the person never saw one:

- The model wrote a plan sentence while leaving a question in
  `Draft.Missing`. Nothing checks that the two agree; `fallbackReply` only
  fires when the sentence is empty.
- Any open question keeps the thread in `drafting`, so the dashboard shows no
  Start, no plan and no question (`applyDraft`, `readyToStart`).
- `Launch` refuses to start while `Missing` is non-empty.
- The model never sees the thread's state, so it says "I'll set it up for
  review" while the person sees nothing.
- "Stop" has no meaning before Start, and phone calls were dropped silently
  because they are off in production.

Patching the draft flow keeps every one of these failure modes possible. This
plan removes the draft stage.

## The product, in one paragraph

You type what you want. Shadway either answers in the chat or starts the job
right away and says, in one sentence, what it's doing. If it needs something
from you, it asks with a question card (numbered choices, one suggested,
"Something else") and keeps working on whatever doesn't depend on the answer.
The Home suggestions fill the box; they are not a gate. Your workspace rules
decide what Shadway may do on its own; anything else becomes a question.
"Stop" stops, "actually, only email" changes the job, and Shadway confirms in
one sentence. If something you asked for isn't available, Shadway says so and
asks how to proceed. A job is one conversation on one page.

## Principles that keep this from needing a refactor

1. **No hidden state.** Everything the runtime knows about a conversation is
   visible in it: a message, a question card, the job header. There is no
   state in which work exists that the person can't see.
2. **Invariants live in code, not in the prompt.** The model chooses; the
   runtime enforces. Every reply is one structured call, and code decides
   what is shown and what happens.
3. **One question mechanism.** Every question a job asks, before or after it
   has done anything, is a decision from Needs you (`docs/NEEDS_YOU.md`).
   Answering in the chat, on the Needs you page, by email or by text all
   settle the same row.
4. **One stream per conversation.** The page subscribes to the thread stream
   only. It carries messages, the job header and question cards, so the page
   never stitches together two streams.
5. **Read models, not checkpoints.** The dashboard never reads the agent's
   checkpoint. The runtime projects what the page needs into indexed columns
   on write.
6. **Idempotent everywhere.** Reserved ids and derived ids, so a retry, a
   crash or a duplicate request finishes the first attempt's work.

## What each message does

Every message goes through one model call that must return one tool call,
`respond`, with an `action`:

| `action` | When | What the runtime does |
|---|---|---|
| `reply` | Greetings, questions, anything that isn't work | Shows the reply. Nothing else changes. |
| `ask` | The work can't even be named yet ("help with my email") | Shows one question card in the thread. Answering it posts the choice as the person's next message. No job exists yet. |
| `start` | The person asked for work | Starts the job in the same reply, opens its questions as decisions, shows the plan (see "The first reply"). |
| `steer` | A job is running and the person changes, pauses, resumes or cancels it | Applies the change at once and confirms it. |
| `answer` | A job has open questions and the message answers one | Settles that decision with the person's text. |

The tool is required (`RequireTool: true`), so prose outside the tool can't
diverge from what the runtime does. The visible sentence is the tool's
`reply` field, streamed as it is written (the current `streamedStringField`
path). Question cards come from structured fields, never from the sentence.

### The first reply

The Job-start and Onb2-running boards fix its shape. It is not one sentence:

- "Here's the plan" and a short list of steps, in the person's terms.
- "It's done when …" with the date.
- Each open question as a card under "Before I send anything", followed by
  what Shadway does meanwhile ("I'll request laptops and Slack invites while
  you decide").
- Small system lines from the runtime, not the model: "Gmail can now send as
  alex@acme.com" and "Acme's 5 standard rules apply, like asking you before
  booking after a deadline · See rules".
- A live activity line ("Reading the New hires sheet") that the job's
  current step replaces as it moves.

The model returns `steps` and `done_when` as structured fields, and the
runtime renders the list, so the plan always matches what the job was given.

### Contract enforced in code

- `start` must name a title, an objective, what counts as done, and the apps
  and kinds of change it needs. Questions are optional, each with 2 to 4
  choices and at most one suggested. A malformed call is retried with a
  correction (the existing `correctionFor` loop), up to the existing limit.
- `start` never waits on a question. If a question blocks all progress, the
  job still starts and its first wake waits on that decision. The person sees
  the job, its header and the card.
- A capability the job needs that the workspace can't use goes in
  `unavailable`. The runtime adds a decision ("Phone calls aren't set up.
  Continue with email only / Set up calling") instead of letting the model
  narrow the job. The catalog sent to the model lists unavailable
  capabilities, marked, so it can name them.
- A sentence that promises work ("I'll…", "I'm setting…") with `action:
  reply` is rejected and retried. This is a cheap pattern check on the reply
  field, a backstop for the required tool.
- The model sees the conversation's state each turn: no job, job running
  (header, open questions), job finished. The prompt never describes a
  review step, because there isn't one.

## Runtime work

### R1. The turn contract (`internal/threads`)

- Replace `configure_delegation` and the control model's `propose_command`
  with one `respond` tool whose schema is a discriminated union on `action`.
  One prompt, one model, one call per message. This halves the code paths in
  `run.go` and removes `ModelReply.TextOnly`, `Draft`, `Summary`,
  `fallbackReply`, `applyDraft` and the `drafting`/`ready` states.
- Context per turn, in cache order: workspace facts (catalog with
  availability, connected and connectable apps, mailbox), then conversation
  state (job header, open questions, last N messages, summary), then the
  message. Keep `SessionID` routing for the provider cache.
- Keep the reply writer, hub, retry loop and stale-reply recovery as they
  are. They already handle streaming, reconnects and crashes.

### R2. Start on message (`launch.go`)

- `start` launches inside the reply run, after the tool call validates and
  before the reply's `done` event. The existing reservation (ids saved
  before anything is created, each step reads before it creates) already
  makes this crash-safe and retry-safe. Keep it.
- Reach: the apps the model named that are connected now, and the kinds of
  change it named (`reachFor`, unchanged). An app the job needs but the
  workspace hasn't connected becomes a decision with a Connect fix. The job
  works on what it can and resumes when the app connects (Phase 5's
  `app_waits` already does the resuming).
- Due date: from the conversation (`dueBy`, unchanged). A question card can
  ask for it when it matters.
- Questions known at start are opened as decisions in the same launch,
  keyed `decision:<mandate>:<n>` so a retried launch never asks twice. The
  first task's id is the mandate id (`service/mandates.go`), so the
  decisions can name their task before it runs.
- Thread states become `chat`, `starting`, `live`, `finished`. A finished
  job's thread takes follow-ups exactly as today (`followUpContext`).
- A refused launch (a plan limit, a disabled model) is shown as a message
  with the reason and a fix. It is never a silent revert to a draft.

### R3. Steering without a confirm step (`commands.go`)

- The person's own message is the authorization, so steering applies at
  once: pause, resume, guidance and deadline changes, narrowing reach.
- "Stop" means pause. Cancel needs the word cancel (or a choice on a "Stop
  for good?" card). A paused job resumes with "keep going".
- Widening reach (a new app, a new kind of change) also applies at once,
  because the person asked for it, and the rules guard still checks every
  change.
- Delete `/v1/threads/{id}/confirm` and `PendingCommand`. Each applied
  change is an audit row and a one-line update in the thread.

### R4. Questions (depends on Needs you section 2)

- Use the `decision` rows, `ask` tool, answer transaction and wake path from
  `feat/needs-you`. Do not build a second question store.
- The thread view lists the job's open decisions with their prompt (headline,
  why, choices, suggested, other). Answering from the chat calls the same
  answer endpoint as the Needs you page.
- `action: answer` from typed text settles the decision the model names,
  with the text as the answer. If the model is unsure which question a
  message answers, it uses `reply` and asks.
- Thread-level `ask` cards (before any job exists) are messages with
  `kind: question` and choices. Answering posts the choice label as a
  message. They hold no state, so they can't dead-end.

### R5. The job header and details (read model)

The agent's working set (`agent.State.Plan`, `WorkItem`) has what the header
and details need, but only inside the checkpoint. Project it:

- New table `job_progress (org_id, mode, mandate_id pk, items_total,
  items_done, items_blocked, active_title, blocked_reason, blocked_fix jsonb,
  status, due_at, updated_at)` and `job_items (mandate_id, item_id, title,
  status, summary, position)`. Written in the same DBOS step that saves the
  state, only when the projection changed (compare a hash), so a quiet wake
  writes nothing.
- `active_title` is the "Now:" text and the live activity line. It comes
  from the active work item, or from the running step when one is in flight.
- A `job.progress` event on the mandate stream when the projection changes.
  The narrator already watches that stream and publishes to the thread hub.
- `blocked_fix` is typed: `reconnect_app {app}`, `connect_app {app}`,
  `raise_limit {limit}`, `answer {decision}`. The page renders buttons from
  it. Nothing is parsed from prose.
- "N rules apply": count of enabled rules whose scope matches the job's
  owner and teams and whose activities intersect its reach. Computed once at
  launch and on rule change (rules are few), stored on `job_progress`.

### R6. One stream, one view

- `GET /v1/threads/{id}` returns messages plus `job` (header fields above,
  mandate id, status) and `questions` (open decisions). One indexed read
  each, no N+1.
- `/v1/threads/{id}/stream` adds `job` and `question` events. The page
  needs nothing else.
- Paged history: `GET /v1/threads/{id}/messages?before=` so a months-long job
  loads the newest page first ("Earlier in this job" fold).

### R7. API and SDKs

- Remove `POST /v1/threads/{id}/start`, `/confirm`, and the start plan
  endpoints. Remove `draft` and `summary` from `Thread`.
- Add `job`, `questions` and message `kind` (`message`, `update`,
  `question`) to `Thread`. Add choices to `JobQuestion` in the SDK.
- Regenerate the TypeScript and Go SDKs and vendor them in the dashboard.

### R8. Migration

- `drafting` and `ready` threads become `chat`. Their drafts are dropped; the
  messages stay. `launching` threads finish their launch first: run the
  existing resume path once during the migration window, then convert.
- Drop `threads.draft`, `threads.summary` and `threads.pending_command`.
  Keep `threads.launch`: it is the start reservation.

### R9. Rules and actions from the conversation

What exists today (checked 2026-10-07):

- **Actions: yes.** A job with apps holds `actions.make`
  (`internal/actionsbind/make.go`). Shadway writes the action, the checks
  run, and it is published for the whole workspace in the starter's name.
  It joins the job only when it fits the job's reach; otherwise the job asks
  first. People can also teach one (`POST /v1/actions/makes`). Nothing to
  build beyond showing the `action.made` event in the chat as a system line
  ("Made an action: Find open slots for Maya and Sam · See it").
- **Rules: half.** Rules are workspace-wide, and the rule writer turns a
  sentence into a rule (`internal/rulewriter`, `POST /v1/rules/preview`).
  But only the Rules page calls it. Neither the chat nor a job can propose a
  rule, and only admins can add one.

To build:

- `respond` gains `action: rule`. When the person states a standing policy
  in the chat ("never call anyone before 9 their time"), the runtime runs
  the rule writer on it and shows the draft as a rule card in the chat: the
  sentence with its underlined parts, "Add rule" and "Not now", as on the
  Rules-add board. Add saves through the same service as the Rules page, so
  it applies to the whole workspace at once.
- A job gains `rules.propose`. After the person answers the same kind of
  question the same way twice, or says "always do that", the job proposes the
  rule as a decision whose choices are Add rule and Not now. One rule writer,
  one save path.
- Who can save: an admin's Add saves at once. For anyone else the card says
  "Ask an admin to add it", which sends the same decision to the
  workspace's admins. The rule is never saved without an admin.
- Every saved rule shows as a system line in the chat ("Added a rule: … ·
  See rules") and on the Rules page's recent changes.

## Dashboard work

### D1. Home (Main and Onb3-typing boards)

- One box, its button labeled Start. Start sends the message
  (`POST /v1/threads`) and navigates to the conversation at once, with the
  first reply streaming in. There is no second Start.
- The box carries the sender chip (which inbox the job sends from) and a due
  chip read from the text as you type. Both go with the message, so the job
  sends from that inbox and gets that deadline. Sender pinning follows Needs
  you section 1.
- While typing, a preview line under the box ("Emails and calls 3
  candidates, then sends invites · About 1 week"). It comes from a cheap,
  debounced estimate call (`POST /v1/threads/preview`, no state saved). It
  is a hint only: it never gates Start.
- "Ready for you" suggestions are loose. Their Start sends the suggestion's
  text as the message, exactly as if you had typed it.
- "Since yesterday" lists what changed across jobs (existing activity feed).

### D2. One conversation page

- One route, `/jobs/[threadId]`. `/threads/[id]` and mandate-id links
  redirect to it.
- Header: title, the status label (Working, Needs you, Stuck, Done), then
  "2 of 6 booked · Due Oct 17 · Now: reading the New hires sheet", then
  Details. Labels and marks as on the Job3 and Job-start boards.
- The person's first message stays at the top as the job's brief.
- Messages: plain prose, lists and tables as on the board. Updates and
  replies look the same.
- Question cards at the end of the chat: numbered choices (keys 1 to 4 pick),
  the suggested one marked, "Something else" opens the box. Several
  questions page 1 of N. Answered cards collapse to "You picked …".
- Stuck (Job-stuck board): the Stuck label, "Paused: Gmail needs
  reconnecting" in the header, Shadway's explanation as prose (what's
  waiting, that nothing went out twice), then a card with the fix button
  from `blocked_fix` and the alternatives ("Send from talent@acme.com
  instead"). The alternatives are decision choices, so they answer through
  the same path.
- Details sheet: the item list with status icons, "3 rules apply · See
  rules".
- Earlier messages fold to "Earlier in this job · 23 messages over 9 days".
  Day labels. Pinned to the newest message (keep `use-follow-scroll`).

### D3. Delete

- `start-card.tsx`, `start-plan.tsx`, `StartRow`, `capability-blocker.tsx`
  (becomes a question card fix), the draft branch of `thread-page.tsx`,
  `readyToStart`, and the confirm UI in `job-page.tsx`.

### D4. Calls (after R5)

- A live call is one row: "On a call with Ana · 0:42 · Listen in ·
  Transcript". A finished call is the outcome line, then the recording, then a
  folded transcript. Phone is off in production until Telnyx is funded, so this comes
  last.
- Built (2026-10-07): `GET /v1/mandates/{id}/calls` and `GET /v1/calls/{id}`
  (`internal/calls`). The call row holds only who and status. The summary,
  recording and transcript stay with Retell and are read for each request,
  so no call content is stored or logged here. Calls show as their own rows
  above the job's questions, not as a message kind.
- Not built: "Listen in". The phone provider has no live audio for a
  listener. Callee names: rows show the number until contacts exist.

## Performance targets

Measured on staging with DeepSeek V4.1 Flash on Fireworks, p50 / p95:

| Moment | Target |
|---|---|
| Send to first visible word | 1.0 s / 2.0 s |
| Send to job running (header shown) | 3.5 s / 6 s |
| Question card answer to job awake | 0.5 s / 1.5 s |
| Thread page load, 500-message job | 300 ms / 600 ms server time |
| Quiet job wake, database writes for the projection | 0 |

How:

- One model call per message, cached prefix first, reasoning off (as now).
- Launch reads (model policy, connected apps, mailbox, catalog) run in
  parallel and reuse the catalog cache.
- Projections write only on change; thread reads are single indexed queries;
  history is paged.
- The hub fans out from memory; the database is written twice per reply, not
  per token (as now).

## Reliability

- **Replay evals.** `evals/chat` holds conversations with assertions, run
  against the real model nightly and before each deploy. It starts with the
  production failure above plus: a vague request, a request needing an
  unconnected app, a request needing an unavailable capability, "stop" while
  running, a typed answer to an open question, a follow-up after a finished
  job. Pass bar: 100% on contract (a job exists when work was asked, no
  promise without a job, every question visible), 95% on judgment.
- **Unit and property tests** for the `respond` union, the reach and decision
  derivation, idempotent launch under injected failures (crash after agent,
  after mandate, after decisions), and the migration.
- **E2E** (Playwright in CI, as for actions and rules): type, see the job
  start, answer a card, see the header move, stop, resume.
- **Logs and metrics**: per turn, the action, retries and why, time to first
  word, time to job running. An alert when a thread has a running job with no
  visible header or an open decision with no card (should never happen).

## Order of work

Each step lands green with tests and is shippable behind the previous UI
until D2 swaps it.

0. **Land the base.** Merge `feat/actions-model` and `feat/actions-ui` (or
   rebase onto them), and land Needs you section 2 (decision storage, `ask`,
   answer and wake). Chat first depends on both.
1. R1 + R2 + R3 on the runtime, with the replay evals. The old dashboard
   keeps working because the runtime still answers its routes until step 4.
2. R4 + R6: questions and the one stream.
3. R5: the job header, items and fixes.
4. R7 + R8 + D1 + D2 + D3 together: the API change, migration and new page
   ship as one release, staging first.
5. R9 rules from the conversation, after R4 (it uses decisions).
6. D4 calls, when phone is on in production.

## Decisions made

- Jobs start without a Start press. Reach is what the model inferred,
  limited to connected apps; the rules guard checks every change.
- "Stop" pauses. Cancel takes the word cancel or a confirm card.
- A request too vague to name the work gets one question card before any job
  exists. Everything else starts a job.
- Needs you decisions are the only question store.
- Call recordings and transcripts are not copied into Shadway; they are
  fetched from the phone provider when someone opens a call.
- A rule said in the chat is saved only by an admin; anyone else asks one,
  and the request waits on the Rules page.

## Open questions

- Should a job that starts with a blocking question count against the
  running-jobs limit before it does any work? Proposed: yes, for simplicity.
- What unit the header counts ("hires ready", "candidates booked"). Proposed:
  the model names it at start (`unit`), and the runtime counts work items.
- Should widening reach mid-job by chat message be logged as a rule-style
  decision on the Rules page's recent decisions? Proposed: yes.
