# Connectors configuration

Business-app connections (Microsoft 365 and Google Workspace today) read
everything from the environment. Every variable is optional: without one, the
process still starts, and the affected apps are listed by `GET /v1/connectors`
with `availability.state: not_configured` and a plain-language reason. Nothing
falls back silently to a less safe path; the only fallback is the auth broker,
and only when it is configured for that app.

How an app becomes connectable:

1. **Our own OAuth client** — the vendor's client id and secret are set and a
   callback URL is known (`SHADWAYD_CONNECTOR_OAUTH_REDIRECT_URL`, or
   `SHADWAYD_PUBLIC_BASE_URL`). Preferred.
2. **The auth broker (Composio)** — our client is absent, `SHADWAYD_COMPOSIO_API_KEY`
   is set, and `SHADWAYD_COMPOSIO_AUTH_CONFIG_IDS` has an entry for the app's
   toolkit. Requests are relayed through the broker's proxy; the connector code
   is identical.
3. Otherwise **not_configured**.

Credentials are sealed with `SHADWAYD_WEBHOOK_MASTER_KEY` (already required).
If that key is missing or malformed, connections are turned off and their
endpoints answer `capability_unavailable`.

## Variables

| Variable | What it does | Secret? | Example | Where to get it |
|---|---|---|---|---|
| `SHADWAYD_MICROSOFT_OAUTH_CLIENT_ID` | Application (client) ID of our Microsoft Entra app registration. Enables Excel, SharePoint & OneDrive, and Outlook. | No | `8f1c2d34-5a6b-7c8d-9e0f-112233445566` | Azure portal → Microsoft Entra ID → App registrations → your app → Overview. |
| `SHADWAYD_MICROSOFT_OAUTH_CLIENT_SECRET` | Client secret of that registration. | **Yes** | `Q~abc…` | App registration → Certificates & secrets → New client secret (copy the Value, not the ID). Rotate before it expires. |
| `SHADWAYD_MICROSOFT_OAUTH_TENANT` | Which accounts may sign in: `common` (any work, school or personal account), `organizations` (work/school only), or one tenant id/domain. Default `common`. | No | `organizations` | Must match the registration's "Supported account types". |
| `SHADWAYD_GOOGLE_OAUTH_CLIENT_ID` | Client ID of our Google OAuth client. Enables Google Sheets, Drive, Gmail and Calendar. | No | `1234567890-abc.apps.googleusercontent.com` | Google Cloud console → APIs & Services → Credentials → Create credentials → OAuth client ID → Web application. |
| `SHADWAYD_GOOGLE_OAUTH_CLIENT_SECRET` | Client secret of that client. | **Yes** | `GOCSPX-…` | Same page as the client ID. |
| `SHADWAYD_CONNECTOR_OAUTH_REDIRECT_URL` | The OAuth callback registered with both vendors. Defaults to `<SHADWAYD_PUBLIC_BASE_URL>/v1/connections/oauth/callback`. Must match the registered URI exactly. | No | `https://api.shadway.com/v1/connections/oauth/callback` | Set by infrastructure; register the same value with Microsoft and Google (below). |
| `SHADWAYD_PUBLIC_BASE_URL` | (Existing.) Also where vendors deliver connector webhooks: `<base>/ingress/connectors/{hook}`. Without it, triggers run on their poll alone. | No | `https://api.shadway.com` | Deployment's public API origin. |
| `SHADWAYD_APP_BASE_URL` | (Existing.) After sign-in the person lands on `<base>/connected?status=connected&connection=con_…` (or `status=failed&reason=…`). Without it the callback shows a short page. | No | `https://app.shadway.com` | Dashboard origin. |
| `SHADWAYD_COMPOSIO_API_KEY` | (Existing.) Enables the auth broker fallback. | **Yes** | `ak_…` | Composio dashboard → Settings → API keys. See `docs/COMPOSIO.md`. |
| `SHADWAYD_COMPOSIO_AUTH_CONFIG_IDS` | (Existing.) `toolkit=ac_…` pairs. Connector toolkits: `excel`, `one_drive` (SharePoint & OneDrive), `outlook`, `googlesheets`, `googledrive`, `gmail`, `googlecalendar`. The mailbox capability already uses `gmail` and `outlook`; those entries are shared, so their auth configs must grant the connector scopes too (below). | No | `excel=ac_1,googlesheets=ac_2` | Composio dashboard → Auth configs. |
| `SHADWAYD_CONNECTOR_BROKER_BASE_URL` | Override for the broker API address. Default `https://backend.composio.dev/api/v3.1`. | No | `https://backend.composio.dev/api/v3.1` | Only for pinning or a test double. |
| `SHADWAYD_MICROSOFT_GRAPH_BASE_URL` | Microsoft Graph address. Default `https://graph.microsoft.com/v1.0`. | No | `https://graph.microsoft.us/v1.0` | Change only for a national cloud or a test double. |
| `SHADWAYD_MICROSOFT_LOGIN_BASE_URL` | Microsoft identity platform address. Default `https://login.microsoftonline.com`. | No | `https://login.microsoftonline.us` | Same. |
| `SHADWAYD_GOOGLE_API_BASE_URL` | Replaces every Google API host (Sheets, Drive, Gmail, Calendar) when set. Default: each API's own host. | No | `http://localhost:9090` | Only for a proxy or a test double. |

## Microsoft: app registration

1. Azure portal → **Microsoft Entra ID → App registrations → New registration**.
   - Supported account types: *Accounts in any organizational directory and
     personal Microsoft accounts* for `common`; *any organizational directory*
     for `organizations`.
   - Redirect URI: platform **Web**, value exactly
     `https://<api domain>/v1/connections/oauth/callback`
     (the value of `SHADWAYD_CONNECTOR_OAUTH_REDIRECT_URL`).
2. **Certificates & secrets → New client secret** → `SHADWAYD_MICROSOFT_OAUTH_CLIENT_SECRET`.
3. **API permissions → Add a permission → Microsoft Graph → Delegated
   permissions**, add:

   | Permission | Used by | Admin consent required by Microsoft? |
   |---|---|---|
   | `offline_access`, `openid`, `email`, `User.Read` | all | No |
   | `Files.ReadWrite.All` | Excel, SharePoint & OneDrive | No, but tenants often restrict user consent |
   | `Sites.Read.All` | Excel, SharePoint & OneDrive | No, but tenants often restrict user consent |
   | `Mail.ReadWrite`, `Mail.Send` | Outlook | No |
   | `Calendars.ReadWrite` | Outlook | No |

   Excel and SharePoint are declared `admin_consent: true`: when a tenant
   blocks user consent, create the connection with `admin_consent: true` and an
   administrator is sent to
   `https://login.microsoftonline.com/<tenant>/v2.0/adminconsent` first; the
   same callback then continues to the person's own sign-in. An admin can also
   press **Grant admin consent** on the API permissions page once.
4. **Branding & properties → Publisher verification**: associate a verified
   Microsoft Partner Network ID. Without it, most tenants show an "unverified"
   warning and many block consent entirely.
5. Change notifications need nothing extra: Graph calls
   `POST /ingress/connectors/{hook}?validationToken=…` when a subscription is
   created, and the endpoint answers it. The public base URL must be reachable
   from Microsoft.

## Google: OAuth client

1. Google Cloud console → **APIs & Services → Library**: enable *Google Sheets
   API*, *Google Drive API*, *Gmail API*, *Google Calendar API*.
2. **OAuth consent screen**: user type *External*, app name, support email,
   authorized domain (`shadway.com`), and the scopes below.
3. **Credentials → Create credentials → OAuth client ID → Web application**.
   Authorized redirect URI exactly
   `https://<api domain>/v1/connections/oauth/callback`.
   Copy the client ID and secret into the two variables.
4. Scopes requested (each connector asks only for its own):

   | Scope | Connector | Google classification |
   |---|---|---|
   | `openid`, `email` | all | non-sensitive |
   | `https://www.googleapis.com/auth/drive.file` | Drive, Sheets (spreadsheet picker) | non-sensitive |
   | `https://www.googleapis.com/auth/spreadsheets` | Sheets | sensitive |
   | `https://www.googleapis.com/auth/gmail.send` | Gmail | sensitive |
   | `https://www.googleapis.com/auth/gmail.modify` | Gmail (read and label) | **restricted** |
   | `https://www.googleapis.com/auth/calendar.events` | Calendar | sensitive |
   | `https://www.googleapis.com/auth/calendar.calendarlist.readonly` | Calendar | sensitive |
   | `https://www.googleapis.com/auth/calendar.freebusy` | Calendar | sensitive |

   Sensitive scopes need **OAuth app verification** (weeks). Restricted scopes
   additionally need an annual **CASA security assessment**. Until verification
   clears, keep the app in *Testing* (up to 100 named test users) or connect
   through the auth broker. drive.file limits Drive and the Sheets picker to
   files Shadway created or the person opened with it (the Google Picker);
   full `drive` is restricted and deliberately not requested.
5. Drive push notifications arrive at `<SHADWAYD_PUBLIC_BASE_URL>/ingress/connectors/{hook}`.
   The address must be HTTPS with a valid certificate. If Google refuses to
   open a channel for the domain, verify the API domain for the project in
   Search Console / the consent screen's authorized domains; triggers keep
   working on the backstop poll meanwhile.

## Operations

- Webhook subscriptions are renewed by the worker's connector loop (every 15
  seconds it renews anything inside its renew-before window and polls due
  watches). Graph mail/calendar subscriptions last under 7 days and drive
  subscriptions about 29; Drive channels last up to 7 days and are replaced,
  not extended. If renewal fails, the backstop poll keeps triggers firing, only
  slower.
- A refused refresh token flags the connection `needs_attention` with a
  "Reconnect it" message; the person reconnects from the dashboard.
