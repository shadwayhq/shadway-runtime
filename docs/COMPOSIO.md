# Mailbox via Composio (Gmail, Outlook)

The `mailbox` capability lets a task send, reply, and read threads in an end
user's own mailbox, and wakes the task when a reply lands in that mailbox.
Composio holds the OAuth connection; Shadway holds the task-scoped grant and
the correlation from sent thread to task.

Composio's managed Google app is the default. Users consent to Composio's app,
so Shadway and its customers never file Google's restricted-scope verification.
Bring your own OAuth client only when you need white-labelled consent screens
or a dedicated API quota.

## Configuration

| Variable | Meaning |
| --- | --- |
| `SHADWAYD_COMPOSIO_API_KEY` | Composio API key. Empty leaves the mailbox provider unregistered. |
| `SHADWAYD_COMPOSIO_AUTH_CONFIG_IDS` | `toolkit=ac_…` pairs, e.g. `gmail=ac_abc123`. Required per toolkit: the auth config is what selects the OAuth app (create it in Composio with "managed" credentials to use Composio's app). |
| `SHADWAYD_COMPOSIO_WEBHOOK_SECRET` | The signing secret of the Composio webhook that targets `<SHADWAYD_PUBLIC_BASE_URL>/ingress/mailbox`, used verbatim as the HMAC key (Composio does not use Svix's `whsec_` encoding). Without it inbound mail is refused (503 until set). |
| `SHADWAYD_PUBLIC_BASE_URL` | The host Composio can reach. Locally, a tunnel (`ngrok http 8082`). |

Composio has no API for registering the delivery endpoint, so the operator does
it once in the Composio dashboard: **Settings → Webhooks → URL** =
`<PUBLIC_BASE_URL>/ingress/mailbox`, then copy the signing secret into
`SHADWAYD_COMPOSIO_WEBHOOK_SECRET`. Trigger subscriptions (`GMAIL_NEW_GMAIL_MESSAGE`,
`OUTLOOK_MESSAGE_TRIGGER`) are created per connection by the provisioner, not by hand.

## Connecting a mailbox

Granting the `mailbox` add-on provisions nothing by itself: a mailbox belongs
to a specific person, so the connection is started explicitly.

```sh
shadwayd entitlements grant --org org_… --mode test --addon mailbox

# Start the OAuth link. The resource is created pending.
shadwayd resources provision --org org_… --mode test --type email_inbox \
  --key <stable key, e.g. the end user's id> \
  --attributes '{"toolkit":"gmail","user":"<end user id>"}'

# Print the consent URL; the user completes Google's consent there.
shadwayd resources connect-url --org org_… --mode test --id mr_…

# After consent: verify the connection, enable the inbound trigger, seal the
# account reference. The reconciler also does this on its own schedule.
shadwayd resources retry --org org_… --mode test --id mr_…
```

### Connecting through the API

The dashboard connects a mailbox without an operator:

1. `POST /v1/resources/mailbox` with `{"provider":"gmail"}` (or `outlook`) and an
   `Idempotency-Key`. It requires an active `mailbox` add-on (`403
   capability_not_enabled` otherwise; set `SHADWAYD_ADMISSION_GRANT_MAILBOX=true`
   to grant it at admission) and installs the managed mailbox capabilities. The
   response is `pending` and carries `connect_url`.
2. Send the owner to `connect_url`. An optional `return_url` is forwarded to
   Composio as the link's `callback_url`, so the hosted page returns the owner to
   the dashboard. Its origin must be listed exactly in
   `SHADWAYD_MAILBOX_RETURN_URL_ORIGINS`.
3. Poll `GET /v1/resources/mailbox/{id}`. While pending, each read re-checks the
   connection at most once every five seconds, so the mailbox turns `active`
   shortly after consent. Once active, the response has `address` (read from the
   mailbox's own profile) and `source`.
4. `DELETE /v1/resources/mailbox/{id}` disconnects it.

API-created connections use the organization id as the Composio user, so every
mailbox of one workspace belongs to one stable Composio identity.

Once the resource is active, any task in that org/mode can be pinned to the
inbox. The agent needs `mailbox.send`, `mailbox.reply`, and
`mailbox.read_thread` in its capabilities (`mailbox.search` and
`mailbox.get_attachment` exist but are not activated for managed tenants).

## What happens on a reply

1. `mailbox.send` records `thread:<id> → task` in `capability_correlations`.
2. A reply arrives in the user's inbox; Composio delivers `GMAIL_NEW_GMAIL_MESSAGE`
   to `/ingress/mailbox`, signed Standard-Webhooks style (`webhook-id`,
   `webhook-timestamp`, `webhook-signature`).
3. The translator verifies the signature, then emits `mailbox.received` with
   correlation keys `account:<connection>` (tenant gate), `thread:<id>`,
   `rfc822:<In-Reply-To>`, `rfc822:<References…>`, `message:<id>`.
4. The correlator resolves the account to a tenant first, then looks the
   remaining keys up inside that tenant only — attacker-controlled headers can
   only ever wake a task in the mailbox that received the message.
5. The task's `wait_for_event` receive is satisfied and the wake runs with the
   message (`from`, `subject`, `body_text` ≤ 1 KiB) in the planner's history.

## Verifying locally

Send a mail from a task to an address you control, reply from that address,
and watch `shadwayd` log the ingress route. `GET /v1/mandates/{id}/events`
shows `external_event.received` followed by the next wake; there are no
`inference.completed` entries between the send and the reply, which is the
point.
