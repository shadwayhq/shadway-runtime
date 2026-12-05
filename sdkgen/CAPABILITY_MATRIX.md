# Schema capability matrix

`sdkgen` is a compiler for **one** API, not a general OpenAPI generator. Its
safety comes from an explicit allow-list: every JSON Schema / OpenAPI construct
the contract uses is listed here with the exact TS and Go rendering. Generation
**fails** when the contract introduces a construct not in this list. That is what
keeps the generator small without letting it silently half-support new shapes.

This matrix is enforced in code by `internal/ir` (see `matrix.go`). When you add a
construct to the contract, add a row here and teach the builder + renderers, in
the same change. A construct marked **unsupported** must make `sdkgen` error out,
never emit `any`/`interface{}` and move on.

Counts are the occurrences in `openapi/openapi.yaml` at the time of writing; they
are a sanity signal, not a contract.

## Supported constructs

| Construct | Count | TypeScript | Go |
| --- | --- | --- | --- |
| `type: object` (properties) | 141 | `interface` | `struct` |
| `type: array` | 55 | `T[]` | `[]T` |
| `type: string` | 278 | `string` | `string` |
| `type: integer` (`format: int64`) | 28 / 8 | `number` | `int64` |
| `type: number` | 4 | `number` | `float64` |
| `type: boolean` | 33 | `boolean` | `bool` |
| `enum` (string) | 50 | forward-compatible union `"a" \| "b" \| (string & {})` | named string type + consts, open |
| `const` | 45 | literal type (union discriminator tag) | typed const |
| `oneOf` + `discriminator` | 39 / 1 | discriminated union; unknown-tag branch preserved | tagged union type; unknown-tag variant |
| `allOf` | 40 | deep-merged interface | flattened struct fields |
| `additionalProperties: <schema>` | 94 | `{ [k: string]: T }` | `map[string]T` |
| `additionalProperties: false` | — | closed interface (no index signature) | plain struct |
| `unevaluatedProperties: false` | 38 | treated as closed after `allOf` merge | closed struct |
| `readOnly` | 2 | present in output model, omitted from input model | output-only field |
| `writeOnly` | 3 | present in input model, omitted from output model | input-only field |
| nullable via `type: [T, 'null']` | 4 | `T \| null` | `*T` |
| nullable ref via `anyOf: [{$ref}, {type: 'null'}]` | 2 | `T \| null` | `*T` |
| `format: date-time` | 7 | `Date` (codec hydrates) | `time.Time` |
| `format: date` | 3 | `string` (date-only) | `types.Date` |
| `format: uri` | 7 | `string` | `string` |
| `format: binary` | 1 | `Blob`/`Uint8Array` (multipart part) | `io.Reader` |
| `pattern` | 50 | type `string`; codec validates | validated in codec |
| `minimum`/`maximum` | 25 / 31 | type `number`; codec validates | validated in codec |
| `minLength`/`maxLength` | 37 / 67 | type `string`; codec validates | validated in codec |
| `minItems`/`maxItems` | 6 / 17 | type `T[]`; codec validates | validated in codec |
| `required` | 174 | non-optional property | non-pointer / required |
| `default` | 100 | optional; codec fills on decode | codec fills |
| `$ref` (internal only) | 774 | referenced type | referenced type |

## Content types (operation bodies/responses)

| Content type | Count | Body kind |
| --- | --- | --- |
| `application/json` | 66 | `json` |
| `text/event-stream` | 2 | `stream` (SSE, `Event` envelope) |
| `multipart/form-data` | 1 | `multipart` (artifact upload, `format: binary` part) |
| `application/pdf` | 3 | `binary` response |
| `text/plain` | 1 | `binary`/text response |
| (no body) | — | `empty` (e.g. 204) |

## Explicitly unsupported (generation must fail)

- `anyOf`, except the exact two-branch null-wrapper `[{schema}, {type: 'null'}]`
  used for nullable refs. General multi-branch `anyOf` is ambiguous without a
  discriminator; model a real union as a discriminated `oneOf` instead.
- `not`, `if`/`then`/`else`, `dependentSchemas`, `patternProperties`.
- External `$ref` (already blocked by the contract test — keep the contract
  self-contained).
- `oneOf` **without** a `discriminator` — the SDK needs a tag to parse unions
  deterministically.
- Tuple-typed arrays (`items` as a list), mixed-type `type` arrays other than
  `["T","null"]`.
- Any `format` not listed above on a type where the format changes rendering.
