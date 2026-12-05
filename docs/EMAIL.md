# Email inside the job

The design canvas's Email row (boards Em-chat through Em-domain) is the target.
This doc records how the runtime makes it real and what each layer owns.

## What already existed

- `mailbox` provider: sends, replies and reads on the job starter's own Gmail
  or Outlook through Composio. Inbound replies arrive as `mailbox.received`.
- `email` provider: sends from Shadway's address through Resend, with
  delivery events (`email.delivered`, `email.bounced`, ...).
- `rulehold`: rules that ask first or hold an action until an allowed hour
  turn a message into an operation the job keeps working beside.

Neither provider kept a record a person could read, and every send left the
moment the model asked for it.

## The email layer (`shadwayd/internal/mailout`)

`mailout` wraps the executor before `rulehold`, so rules run first and a
rule-held send that is later approved still passes through it.

For `mailbox.send`, `mailbox.reply` and `email.send` it:

1. Refuses a send to anyone on the workspace's do-not-email list.
2. Writes a `job_emails` row: who, subject, body (sealed), sender, batch.
3. Picks when it leaves: after the hold (30 seconds by default, so anyone
   watching can edit or stop it), a few seconds after the previous email from
   the same address, inside sending hours in the recipient's time zone when
   it can be told, and under the address's daily limit.
4. Places an `email.send` operation and returns at once with the email's id
   and when it sends. The job keeps working.

The `email.send` driver waits until the email's time, takes any edit a
person made, adds the signature and the AI line, sends it through the
provider under the loop's idempotency key, and records the outcome.

The signature and the AI line are added at send time, not by the model, so
the model cannot leave them out. The AI line goes only on emails to someone
outside the workspace's own domains.

## What happens after

- Resend delivery events move a Shadway-address email to delivered, bounced
  or complained.
- A mailbox reply on the email's thread is recorded as an inbound email on
  the same job, and moves the outbound one to replied. Its full HTML is read
  from the inbox (inline images embedded), so it shows as written; the job
  still wakes on the clipped preview only.
- A reply to a Shadway or custom-domain address reaches Resend, which
  receives for mail.shadway.com. Resend's `email.received` webhook carries
  only an id: the provider reads the email, routes it only if it answers a
  Message-ID Shadway sent (In-Reply-To or References) and DMARC doesn't fail,
  and emits `email.received`. The email layer records it beside the email it
  answers, only when it came back to the address that sent it. New emails
  that answer nothing are dropped: receiving is replies only for now.
- A bounce notice from a mail server in the sender's inbox moves the original
  email to bounced. The job then gets the bounce like any other reply.
- Every change appends a public event (`email.scheduled`, `email.sent`,
  `email.delivered`, `email.bounced`, `email.received`, `email.stopped`), so
  the job page and webhooks see it.

## Settings

`email_settings` (one row per workspace, defaults when missing): hold
seconds, sending hours, daily limit per address, who Shadway may email, and
whether emails outside the workspace end with the AI line.
`email_suppressions`: the do-not-email list. A person's signature lives on
their profile.

## API

- `GET /v1/mandates/{id}/emails`, `GET /v1/emails/{id}`
- `PATCH /v1/emails/{id}` edits a scheduled email; `POST /v1/emails/{id}/stop`
- `POST /v1/email_batches/{id}/stop` stops the rest of a batch
- `GET|PUT /v1/email_settings`, `GET|POST|DELETE /v1/email_suppressions`
- `GET /v1/email_senders` lists sending addresses with their counts
- `POST|GET /v1/email_domains`, `POST /v1/email_domains/{id}/verify`
