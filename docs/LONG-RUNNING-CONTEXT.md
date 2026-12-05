# Long-running context: the runtime-owned working set

Long tasks used to break down because the planner rebuilt the task every wake from a 64-step transcript and a 400-character note it wrote to itself. Once the window slid past an early failure, the model retried it. Now the runtime keeps the task's working state, and the model sees a compact view of it every wake.

## What the runtime keeps

All of this lives in `agent.State` and is checkpointed with it.

- **Work plan** (`State.Plan`): the task split into items. The model proposes changes with the `update_plan` tool; the runtime validates each one (`agent/workplan.go`).
- **Attempts** (`State.Attempts`): every action the task tried, filled in from recorded events by `reduce` (`agent/reduce.go`).
  - Each attempt keeps the channel's answer (`Transport`) and reconciliation's finding (`Effect`) separately.
  - Failed attempts never age out.
- **Commitments** (`State.Commitments`): promises the task made or received.
  - Each one cites the step it came from.
  - The runtime records whether its source is the task's own action or an outside party's word.
- **Progress** (`State.Progress`): the stall counter, and the notices the model reads on its next wake.

## The rules that carry the trust boundary

- **An item closes only on evidence that is strong and linked.**
  - *Strong* means one of: a confirmed effect, a verified fact, an answered wait, the person's input, or a read.
  - *Linked* means it came from this item's own attempts.
  - A write the channel merely accepted (an email that sent) closes the item as `unconfirmed`. The finish check treats an unconfirmed item as still open.
  - A strong read made after an unconfirmed closure can confirm it, since verification necessarily happens after the item closed. The person's confirmation can too.
- **`finish(success)` is checked by the runtime** (`checkFinish`). It passes only when:
  - every item is closed on its own evidence,
  - no commitment is still open. Settled ones (discharged, canceled, or breached) don't block: a missed ACH date that was paid three days later is history, not an open obligation,
  - no operation is still running.
- **A repeat of a permanently failed attempt is refused.**
  - "The same attempt" is the capability's call. For example, a resend to a bounced address counts as the same attempt whatever its wording; two payments never do.
  - Only failures a retry can't fix block a repeat: a definitive failure, a refuted effect, a security refusal, or a policy denial under the same mandate version.
  - The block lifts once the task makes progress after the failure. A 403 that needed a maintainer's approval is worth retrying once the approval arrives.
- **Progress means a change in task state, not activity.** Four successful searches that teach the task nothing are a stall.

## Configuration (shadwayd)

| Variable | Values | Default | Effect |
|---|---|---|---|
| `SHADWAYD_CONTEXT_COMPILER` | `working_set`, `transcript` | `working_set` | `working_set` renders the new layout with a stable, cacheable prefix. `transcript` is the old 64-step layout, kept for rollback. |
| `SHADWAYD_AGENT_GUARDS` | `off`, `warn`, `enforce` | `warn` | Runs the stall governor, repeat block, and finish check. `warn` records what each would have done and changes nothing. |
| `SHADWAYD_PLANNER_REASONING_EFFORT` | `low`, `medium`, `high`, `none` | vendor default | Caps the planner's hidden reasoning. With the working-set prompt, DeepSeek V4.1 Flash spends about 90% of its output on hidden reasoning at the default effort, so a call can outlast the 2-minute HTTP timeout. In the smoke eval, `low` finished the same tasks in a fraction of the time. |
| `SHADWAYD_PLANNER_ROUTINE_REASONING_EFFORT` | `low`, `medium`, `high`, `none` | the full-turn effort | Effort for a routine turn: the job continuing straight from its own last step, with nothing new from outside and no guard notice. First turns, replies, answers, timers, and refused finishes keep the full-turn effort. |
| `SHADWAYD_PLANNER_ROUTINE_MODEL` | a qualified model id | the job's model | Model for a routine turn. A workspace whose model policy refuses it, or a model without tools, falls back to the job's own model. |

The loop's step sequence changed, so deploy with a new `SHADWAYD_APP_VERSION`.

## Rolling out `enforce`

In `warn` mode every guard decision is a `loop.note` in the ledger. Read them with `shadwayd trace --mandate mnd_…`:

| Loop note | Meaning |
|---|---|
| `repeat_would_block` | The run retried something that had already failed for good. |
| `finish_would_reject` | The run finished without the evidence `enforce` requires. The detail says what was missing. |
| `stall_warn`, `stall_would_pause` | The run went 3 or 6 planning turns without a change in task state. |

Before you set `SHADWAYD_AGENT_GUARDS=enforce`, check that these notes flag real problems and not legitimate work.

One guard acts in `warn` mode too. A run that goes 30 planning turns without a change in task state stops and asks the person how to proceed, as `enforce` does after 6. A job may run for months, so the run's limit of 3,000 turns is only a backstop, and this is what stops a model that keeps working without moving the task.

Under `enforce`:
- a blocked repeat is a proposal rejection (`repeat_blocked`),
- a refused finish is a `finish_rejected` note, and the run continues,
- after the rejection budget runs out, or when only the person can confirm an outcome, the run asks the person with `request_input`,
- a stall pause asks the person how to proceed.

## Prompt layout (`agent.WorkingSetCompiler`)

1. **System prompt:** identical for every task and wake.
2. **Task contract:** goal and authority. It is a cache breakpoint, identical across a run's wakes until the mandate is amended.
3. **Working set:** now and usage, the plan, the active item with its attempts, everything under "Do not repeat", facts with provenance, commitments with who owes whom and by when, waits, operations, and the runtime's notices.
4. **Recent steps:** at most 12, from when the active item started. Outside text sits in `<untrusted>` tags and never takes the assistant role.
5. **Trigger and instruction:** the triggering event, then the turn instruction.

The `inspect` tool re-reads a closed item's full history, or specific steps by their `e<n>` handle, from `State.History`.

## Known limits

- **`inspect` reaches back about 400 steps.** State is saved after every step, so a job that runs for months keeps only its most recent steps in State. Once there are more than 600, the oldest are dropped down to 400. They stay in the ledger, and the plan, attempts, facts and commitments keep what they established, but `inspect` can't re-read them.

- **A read proves the read happened, not that it said what the item needed.** A successful read counts as strong evidence for its own item, but the runtime can't check that the read's content satisfies a free-form `DoneWhen`. In the smoke eval, the model closed "laptop delivered" by citing a status read that said "shipped". Only structured `Criteria` over verified facts close that gap, and read results don't become facts yet.

- **Repeat policies aren't persisted with capability revisions.** Capability revisions don't store `RepeatPolicy` yet, so `runtimeadapt` mirrors the built-in providers' policies in a table. Any other action fingerprints on its full params.
- **Only the Anthropic driver places explicit cache breakpoints.** DeepSeek and other automatic-caching vendors reuse the stable prefix without them.

## Evaluating

`shadwayd/evals/longrun` runs the real loop and planner against a simulated world with virtual time: an invoice collection, an employee onboarding, and a supplier quote comparison. It grades the world's end state, not the model's claims. It needs a model key, and it only builds under the `eval` tag. See `longrun/doc.go`.
