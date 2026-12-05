# Inbound SMS and conversations

Status: the runtime is built on `feat/inbound` (milestones 1–6 and the
contacts read API). The dashboard, Slack and Teams channels, and staging
setup remain.

## Model

- **Contact.** A person or business the org exchanges messages with. It has
  one or more **identities** (phone, email). An identity is `claimed` when all
  we have is the sender's word for it, and `verified` when it was proven
  through a channel already on file.
- **Conversation.** One thread between a contact address and one workspace
  number. Texts belong to a conversation, never to a job.
- **Conversation jobs.** Jobs link to conversations. One thread can span many
  jobs over time, and one job can take part in several threads.

Message text is stored in `conversation_messages.body`. If the
protected-data guard matches the text (a card number, an SSN, or a registered
secret), the body is stored empty and `body_withheld` is set. The plaintext
then never reaches a durable surface or a model.

## Routing order

Every inbound text goes through these steps, in order:

1. **Resolve the sender to a contact.** An address we haven't seen becomes a
   new contact with a claimed identity. A known contact texting from a new
   number is also claimed and unverified, until someone links the two.
2. **Active job.** If a running job linked to the conversation is waiting on
   it, deliver the text to that job.
3. **Recent job.** If a job with this contact completed, failed, or expired
   within the last 30 days, reopen it with its history.
4. **Standing order.** If a standing order matches, that order handles the
   text.
5. **Intake.** Otherwise, the number's assigned agent handles the text under
   a narrow intake mandate.
6. **No agent assigned.** Log the text to the contact's conversation and send
   it to the org's notification channel: Slack or Teams, falling back to
   Needs you. Send at most one neutral acknowledgment, from the org's name.

These rules always apply, whatever the routing:

- **Consent keywords are deterministic.** STOP, START, and HELP are handled
  before any agent sees the message.
- **Replies come from the org's name.** If someone asks whether they're
  talking to a person or a bot, the answer is honest.
- **Unverified senders can't touch sensitive details.** Any request involving
  payment details, identity, or bank information from an unverified sender is
  blocked until it's verified through the contact on file.

### Intake authority

An intake job can:

- acknowledge the text
- ask clarifying questions
- attach the text to an existing job
- open a new job

It can't commit to anything: it can't accept quotes, confirm dates, or change
payment or contract details. Those go to the job whose mandate authorizes
them, or to a person. It only says "we'll follow up" if it actually opened a
job or notified a person.

Commitments aren't actions in this system. An agent commits by writing "yes,
Tuesday works" in a reply. So "can't commit" takes three layers:

1. **Grants.** Intake gets only `sms.reply`, `sms.read_conversation`,
   `sms.attach_to_job`, `sms.open_job`, and `sms.escalate`. The gateway's
   namespace scoping denies everything else. `sms.send` is a prohibited action.
2. **Declared commitments.** `sms.reply` carries a `commits` flag. The channel
   refuses an intake reply with `commits: true`.
3. **A deterministic check on reply text.** It catches commitment language the
   model didn't declare (acceptance, confirmation, payment and contract terms)
   and escalates the reply instead of sending it. It follows the pattern of
   `agent/principal_claims.go`.

## What the runtime has today

These gaps shape the milestones:

| Gap | Consequence |
|---|---|
| No contact entity. `counterparties` is unused and scoped to one mandate. | New `contacts` and `contact_identities` tables (migration 0089). |
| SMS sends aren't linked to a task or a destination. | The outbound path must write `conversation_messages` and `conversation_jobs`. |
| Terminal mandates can't be reopened. Resume only works from `paused`, amendments reject terminal mandates, and the old signed authority may have expired. | Reopening needs a new command and a new authority version. See milestone 3. |
| Ingress wakes a finished task silently: the event is recorded and the signal is never read. | The router checks mandate status and the latest run itself before it calls `ingress.Router.Route`. |
| No standing orders, routines, or triggers. | The router has a standing-order port that matches nothing until those exist. |
| No system actor. `mandates.created_by` must be a human or an API key actor. | Mint one `organization` actor per (org, mode) for inbound work. Job-finished emails set to "mine" won't reach anyone for these jobs, so intake notifications use "all". |
| No Slack or Teams delivery. Needs you lists approvals only, and every event, approval, and need requires a mandate. | Milestone 5 adds an org-scoped attention item. Slack and Teams plug into it later. |

## Milestones

Each milestone is one commit on `feat/inbound`.

**1. Receive and record** (built)
- Migration 0089: contacts, identities, conversations, messages, and
  conversation jobs.
- `POST /ingress/sms`:
  - Verifies the Ed25519 signature.
  - Parses `message.received` and `message.finalized`.
  - Canonicalizes addresses.
  - Records the text and queues it for routing in one transaction.
  - Answers well inside Telnyx's 2-second window.
- `SHADWAYD_TELNYX_PUBLIC_KEY` enables the route.

**2. Consent and active-job delivery** (built)
- A router worker leases due messages. It batches a conversation's pending
  texts, whose arrival is delayed by an 8-second burst window.
- Consent keywords update `conversations.consent` and stop there. Sends to an
  opted-out conversation are refused, and Telnyx error 40300 maps to the same
  refusal.
- The outbound `sms.send` records the message, links the job, and opens an
  `external_reply` continuation keyed on the conversation.
- Deliver to an active job: resolve the mandate's latest run, then route
  through the existing ingress pipeline so the task's await wakes.

**3. Reopen recent jobs** (built)
- `CommandReopen` works from completed, failed, or expired, within 30 days of
  last activity, and not from canceled.
- In one transaction, reopen:
  - issues a new authority version with a fresh expiry
  - re-checks open-mandate capacity
  - allocates the next run with the inherited state
  - appends the texts
- Start is best-effort, backed by the reconciler.

**4. Intake** (built)
- Add the `sms.reply` action (conversation-scoped, no `to`) and
  `sms.read_conversation`.
- Add the `conversation.attach_to_job` and `conversation.open_job` actions.
- Build the intake authority preset (above) as an attenuation of the assigned
  agent's authority, using the organization actor.
- Add the commitment-language check on replies.
- Add the verification gate for sensitive requests from claimed identities.
- Loop and abuse limits, enforced in the router:
  - at most 20 auto-replies per conversation per hour
  - no intake for our own numbers, short codes, or group MMS

**5. Notify when no agent is assigned** (built; Slack and Teams are an interface only)
- An org-scoped attention item ("inbound text needs a person").
- Email through the existing notify dispatcher.
- An optional neutral acknowledgment, from the org's name.
- A channel interface for Slack and Teams, to be implemented later.

**6. Delivery status, MMS, reconciliation** (built; media for texts that reach no job stays as vendor URLs until artifacts can belong to a conversation)
- Download MMS media into the artifact store when it arrives, and check the
  hash.
- Reconcile inbound messages Telnyx dropped after 6 attempts.

## Dashboard

There's no Messages inbox in the primary nav.

- **Contact page.** Identities with their verified or claimed state, the
  conversation threads, and linked jobs. It needs shadwayd endpoints
  `GET /v1/contacts`, `GET /v1/contacts/{id}`, and
  `GET /v1/conversations/{id}/messages`.
- **Job timeline.** The texts in and out of this job's conversations, shown
  inline in the steps feed. Show "Text from {contact}", not "Received …".
- **Phone numbers.** An "Answers texts with" agent picker, reusing
  `PhoneNumber.agent`.
- **Needs you.** Merge the new org-scoped attention items with approvals.
- **10DLC registration.** A customer flow to register a brand and campaign
  through Shadway. It's a separate workstream; the operator registers the
  platform campaign by hand in the meantime.

## Telnyx setup (ops)

- Create one messaging profile per environment:
  - `webhook_url = {SHADWAYD_PUBLIC_BASE_URL}/ingress/sms`
  - `webhook_api_version = "2"`
  - opt-out handling on
- Put the account public key (Portal → Keys & Credentials → Public Key) in
  `SHADWAYD_TELNYX_PUBLIC_KEY`, and add it to the Terraform secret list.
- Every number must be on the environment's profile
  (`PATCH /v2/phone_numbers/{id}/messaging`) and assigned to the 10DLC
  campaign.
- Production has `enable_telnyx = false` today.

## Telnyx facts this relies on

- A delivery must be answered with 2xx within 2 seconds. Telnyx then makes 3
  attempts, plus 3 to the failover URL, and drops the event. Duplicates and
  reordering both happen. Dedupe on the message id and order by `received_at`.
- The signature is Ed25519 over `{telnyx-timestamp}|{raw body}`. Deliveries
  with timestamps more than 5 minutes off are rejected.
- Opt-out keywords only count when they are the whole message. Telnyx sends
  the auto-reply itself. `autoresponse_type` is undocumented in the schema, so
  the body is classified too.
- Media URLs expire after 30 days.
- A number belongs to exactly one 10DLC campaign.

Sources:
- https://developers.telnyx.com/docs/messaging/messages/receiving-webhooks
- https://developers.telnyx.com/docs/messaging/messages/advanced-opt-in-out
- https://developers.telnyx.com/api/errors/40300
- https://developers.telnyx.com/docs/messaging/10dlc/campaign-registration
