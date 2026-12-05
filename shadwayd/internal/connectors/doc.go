// Package connectors is the port between the recipe runtime and the business
// systems a workspace connects: spreadsheets, drives, mail and calendars
// today; construction, finance and CRM systems as they are added.
//
// A connector is a declaration plus a small adapter. The declaration is a
// [Manifest]: identity (id, name, the domain its logo is fetched for, and a
// status), how a person authorizes it, the account scopes a builder picks
// from, the objects and fields it offers with their input roles, its
// triggers, its idempotency strategy per object, how each write is read back
// by a Verify node, its limits, how vendor errors map onto the closed error
// set, and starter templates. The adapter implements [Connector]: Metadata
// for pickers, Do for one node operation, and Verify for reading a write back.
//
// The core runtime never names a vendor; this package and its sub-packages
// are where vendor code lives in the service. Sub-packages:
//
//   - rest: the HTTP client every adapter uses — retries with backoff for
//     requests that are safe to repeat, per-connection rate and concurrency
//     limits, response size ceilings, and HTTP-status error mapping.
//   - oauth: the authorization-code flow with PKCE, signed state, token
//     exchange and refresh.
//   - broker: the fallback auth broker used when the deployment has no OAuth
//     client of its own for a vendor; connectors call the vendor API through
//     it unchanged.
//   - webhook: signature and shared-secret verification helpers.
//   - connectortest: the conformance suite every connector passes.
//   - msgraph, excel, sharepoint, outlook: Microsoft 365.
//   - google, sheets, drive, gmail, calendar: Google Workspace.
//   - comingsoon: catalog entries for apps that are listed but not buildable.
//   - builtin: the registry the service composes from all of the above.
//
// # Invariants
//
//   - A [Connection] carries an authenticated HTTP client. It is built only by
//     the executing path after an Allow verdict, and is never logged, never
//     serialized and never sent to a model: its String, GoString and LogValue
//     methods redact everything but identifiers.
//   - Do honors [Request].IdempotencyKey according to the object's declared
//     [IdempotencyStrategy]. A replay of a key returns the first outcome and
//     does not dispatch the effect again. When the connector cannot know
//     whether an interrupted write landed it returns an [Error] with code
//     unknown_outcome and an indeterminate [Response]; the caller runs the
//     Verify node rather than retrying blindly.
//   - Errors carry a closed [Code]. A vendor's own message never reaches a
//     result; it stays in the wrapped error for logs.
package connectors
