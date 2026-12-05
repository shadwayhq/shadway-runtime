# Calls: numbers, live calls and call records

Status: in progress on `feat/calls`. Design: the "Phone: numbers, calls and
texts" row on the dashboard redesign canvas (boards Ph-settings, Ph-number,
Ph-get, Ph-live, Ph-call, Ph-person). Texting is deferred until the 10DLC
flow lands; international numbers and number porting are later features.

## Goals

- Every call a job makes or takes leaves a durable record: who, when, how
  long, what was said (with timestamps), the recording, what was agreed, and
  what happened after.
- A person can follow a call while it happens, steer it with a private note,
  listen in, take it over, or end it, from the job page.
- Shadway always says it's an AI, asks before recording, and calls only in the
  hours the workspace allows, in the callee's time zone.
- Vendor keys never reach a browser. Every live control goes through the
  runtime, which checks the caller can see the job.
- Nothing is lost on a crash, a duplicate webhook or a missed webhook, and
  lists stay index-backed as workspaces grow.

## What exists (before this work)

- `phone_calls` is the transport claim row (no-redial discipline), linked to a
  `phone.call` operation that the op driver advances from Retell webhooks.
- Webhooks are verified and translated into `external_event.received` with a
  compact payload. Transcripts and recordings are deliberately never in that
  payload: it reaches the planner, and call content is untrusted.
- Numbers are bought at Telnyx, imported into Retell, and pooled per agent.
- Live control (`UpdateLiveCall`, `StopCall`) exists inside the runtime only.

## 1. The call record

The content of a call (transcript, recording, analysis) is product data for
people, not input for the planner. It flows on its own path: the phone
provider hands every verified webhook's call detail to a `CallObserver`
alongside the existing translator, and shadwayd persists it. The planner still
only sees the summary fact it sees today.

### Storage (migration `0172_calls.sql`)

`phone_calls` gains the product columns (it already is the call row; adding a
second table would split one call across two keys):

```
id              text unique      public id, "call_<ulid>"
mandate_id      text             denormalized from the operation, for lists
contact_id      text → contacts  the other party, resolved or created
started_at / ended_at timestamptz
duration_ms     bigint
end_reason      text             vendor disconnection reason, normalized
summary         text             post-call analysis (untrusted)
voicemail       bool             reached voicemail
consent         text             unknown | agreed | declined | off
consent_at_ms   int              offset into the call where it was given
recording_status text            none | pending | stored | declined | deleted | failed
recording_key   text             object store key
recording_bytes bigint
taken_over_by   text → actors    a person took the call over
taken_over_at   timestamptz
ended_by        text → actors    a person ended the call
retain_until    timestamptz      when recording and transcript are deleted
```

Inbound calls get rows too (operation_id `inbound:<call_id>`, as the original
migration intended), created at the inbound decision with Retell's
preallocated call id.

`phone_call_transcripts (call_id pk, items jsonb, version int, updated_at)`:
the whole transcript as one document. Retell resends the full transcript on
every turn and revises the turn in progress, so replacing the document is both
idempotent and correct; per-row upserts would have to reconcile revisions.
A call is at most an hour, so the document stays small. Items:

```
{kind: "speech", speaker: "shadway"|"person"|"you", text, start_ms, end_ms}
{kind: "agreed", text, at_ms}          a commitment the gate approved
{kind: "consent", agreed: bool, at_ms}
{kind: "action", action, status, at_ms}
```

`phone_call_notes (id, call_id, author_actor_id, text, created_at,
delivered_at)`: private notes a person sent Shadway mid-call. Kept apart from
the transcript so a transcript replace never drops one.

Indexes: `(org_id, mode, mandate_id, attempted_at desc)`,
`(org_id, mode, contact_id, attempted_at desc)`,
`(org_id, mode, phone_number_id, attempted_at desc)`, partial
`(retain_until) where recording_status = 'stored' or transcript exists`.

### Ingestion

- `transcript_updated` (enabled on the agent's `webhook_events`): replace the
  transcript document, bump `version`, `pg_notify('call_changed',
  org|mode|call_id)`. Retell does not order or block its webhooks, so a live
  update is dropped once the call has ended or when it holds fewer turns than
  the stored one; the transcript that comes with the end always wins.
- `call_ended`: timestamps, duration, end reason, final transcript. Queue the
  recording copy (`recording_status = pending`) only when the person agreed.
  A call that ends with consent still unknown (voicemail, a hangup before the
  question) keeps neither recording nor transcript; the recording's URL is
  remembered so agreement carried by a later webhook can still queue it.
- `call_analyzed`: summary, voicemail flag.
- The observer runs in the webhook request after verification and before the
  translator's event is routed, and is idempotent (whole-document replace,
  monotonic timestamps), so a redelivery or out-of-order event is harmless.

### Recordings

Retell's recording URL is a vendor URL with its own retention. A worker copies
it into the object store (`calls/<org>/<call_id>.wav`), then the record points
at our copy and retention is ours. The worker claims `pending` rows with
`for update skip locked`, retries with backoff, and marks `failed` after the
vendor URL expires. The API streams the audio through the runtime with Range
support (or a short signed URL when the store supports it), never the vendor
URL.

Retell keeps its own copy only as long as the agent's
`data_storage_retention_days` (set to 7) for debugging. A call that ended
without the person's agreement to record, or that carried a protected value,
has Retell's copy deleted (`DELETE /v2/delete-call/{id}`) 30 minutes after it
ends and once its operation has settled, so "not kept" holds at the vendor too.
`vendor_deleted_at` marks it done; a failed delete retries on its lease.

### Retention

A sweeper deletes the recording object and transcript document past
`retain_until` (set at call end from the workspace setting) and marks
`recording_status = deleted`. The row, summary and timestamps stay so the job
history stays whole.

## 2. Live calls

- **Transcript:** `GET /v1/calls/{id}/stream` (SSE). It subscribes to
  `call:<id>` on the wakehub before reading, sends the transcript and notes,
  then sends the new document on every wake. LISTEN/NOTIFY fans out across
  instances, and the slow backstop poll covers a lost notification. No vendor
  websocket is held open.
- **Note to Shadway:** `POST /v1/calls/{id}/notes {text}` stores the note and
  injects it with `update-live-call` (`additional_context`, no forced
  response), so Shadway works it in at a natural point. The note is framed as
  coming from the person who sent it.
- **Listen in:** `POST /v1/calls/{id}/listen` returns Retell's per-call audio
  token. The browser SDK joins the audio with it. Its other requests are
  rewritten to our endpoints, and it is opened with `transcript: false` (the
  transcript socket would need the vendor key).
- **Take over:** `POST /v1/calls/{id}/take_over {participant_id}`. Records who
  took over; the op driver then treats the call as human-handled (no more
  injected context), and the record shows it.
- **End:** `POST /v1/calls/{id}/end` stops this call only (not the job) and
  records who ended it.
- Every control is audited (`call.listened`, `call.taken_over`, `call.ended`,
  `call.noted`). Any member who can see the job can use them; there are no
  per-job permissions in the runtime today.

## 3. How every call works (workspace settings)

`phone_settings (org_id, mode, record_calls bool, hours_start smallint,
hours_end smallint, weekdays smallint, voice_id text, retention_days int,
updated_at, updated_by)`, defaults: record with consent, 8:00–20:00,
Monday–Friday, the default voice, 90 days. `GET/PATCH /v1/phone_settings`
(admin to change).

- **Say it's an AI:** always on, in the agent's prompt. Not a setting.
- **Record calls:** the agent asks right after introducing itself and reports
  the answer with a `shadway_record_consent {agreed}` tool. On "no" the call
  continues; at the end the recording and transcript are dropped and only the
  summary is kept. With recording off, the agent does not ask and nothing is
  kept beyond the summary.
- **Calling hours:** checked when a `phone.call` is placed, in the callee's
  time zone (from the number, via libphonenumber's time zone map; ambiguous
  numbers use the most conservative zone). Outside the window the action
  returns a retryable `outside_calling_hours` with the next opening, which the
  job sees and plans around.
- **Voice:** a short curated list with preview audio, applied per call with
  `agent_override.agent.voice_id`, so one Retell agent serves every voice.
- **Retention:** 30, 90 or 365 days.

## 4. Numbers

- **Search:** `GET /v1/resources/phone/available?area_code=&type=local|toll_free`
  lists up to 10 numbers with their city.
- **Buy a specific number:** the existing create takes `e164`.
- **Shows as:** `display_name` (Telnyx CNAM listing, 15 characters, local US
  numbers only). The page says most phones show it within three days.
- **Default:** one number per workspace is the default outbound number.
- **When someone calls:** `inbound_mode` is `answer` (Shadway answers, finds
  the job the caller belongs to and continues it there; with no job it takes
  a message and raises it in Needs you) or `voicemail` (a greeting and a
  message, read into the right job). `greeting` overrides the first line.
  Forwarding to a person is a later feature.
- **Used by:** "Everyone". Team scoping waits for teams in the runtime.

## 5. People

Calls create or reuse the contact for the other number
(`contact_identities` already holds phone identities for texts). The contact
API gains the person's calls, so the person page shows calls and texts
together. Local time and "Shadway can call after …" come from the number's
time zone and the workspace calling hours.

## 6. The voice agent

The agent's instructions are rewritten to match the boards: it introduces
itself as Shadway, an AI assistant calling for the workspace, asks to record,
says it's an AI whenever asked, and uses `shadway_commit` before anything
binding. Its tools: `end_call`, `shadway_commit`, `shadway_action`,
`shadway_request_input`, `shadway_record_consent`. `webhook_events` adds
`transcript_updated`.

## Order of work

1. Call record: migration, observer, transcript/notes storage, recording copy,
   `GET /v1/calls`, `GET /v1/calls/{id}`, recording stream, SSE stream.
2. Live controls: notes, listen, take over, end.
3. Settings, consent tool, calling hours, voice, retention, agent rewrite.
4. Numbers: search, buy specific, shows-as, default, inbound modes and
   callback routing.
5. Dashboard: Settings → Phone numbers (list, one number, get a number), live
   call in the job, call page, person page.

## Not in this work

International numbers, porting, forwarding to a person, writing to a person
from their page, the native phone app, team-scoped numbers, texting.
