# browserd

browserd drives a Steel browser session with Playwright for shadwayd's browser
runs. It runs as a sidecar container on the same Cloud Run instance as
shadwayd and listens on loopback only.

The model picks elements by ref from an accessibility snapshot
(`button "Place order" [ref=e14]`). browserd checks that the ref still names
the element the commit barrier classified before it acts, so the classified
element and the clicked element are the same.

## API

Every call is `POST /v1/sessions/{id}/{verb}` with a JSON body, a
`Authorization: Bearer $BROWSERD_TOKEN` header, and the caller's `lease`.

| Verb | Body | Returns |
|---|---|---|
| `attach` | `cdp_url`, `lease` | `{ok}`. A new lease supersedes the old one. |
| `detach` | `lease` | `{ok}` |
| `observe` | `screenshot?`, `sensitive?` | An observation: `snapshot_id`, `tree`, `tree_hash`, `tabs`, `dialog?` |
| `describe` | `snapshot_id`, `ref` | `{element}` with role, name, form facts, and `frame_origin` |
| `act` | `snapshot_id`, `action`, `sensitive?` | `{outcome, error_code?, candidate?, observation}` |
| `read_text` | `ref?`, `snapshot_id?` | `{text}` |
| `protected_fill` | `snapshot_id`, `ref`, `expect`, `value` | Same as `act`. The value is never logged or echoed. |

`GET /healthz` needs no token.

An `outcome` of `not_applied` guarantees nothing reached the page. An
`indeterminate` outcome means the act may have landed; reconcile it by
observing, never by resending.

## Run and test

```sh
npm install
BROWSERD_TOKEN=$(openssl rand -hex 16) npm start
npm test        # needs Chrome; set CHROME_PATH if it isn't in the default location
```

The tests use the fixture pages in `../evals/browser/fixtures`.
