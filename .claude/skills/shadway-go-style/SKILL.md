---
name: shadway-go-style
description: Shadway's Go style guide (based on the Uber Go Style Guide). Invoke before writing, editing, or reviewing ANY Go code in this repo — every .go file task — naming, error handling, concurrency, struct initialization, tests, and package layout all follow these conventions. The full guide is in references/style.md for detailed lookups.
---

# Uber Go Style Guide

Follow these conventions in all Go code you write, edit, or review. This is a
condensed version of the [Uber Go Style Guide](https://github.com/uber-go/guide)
(pinned copy: `references/style.md` — read the relevant section there when a
rule's rationale or edge cases matter).

Above all else: **be consistent** with the surrounding codebase. Apply style
changes at package level or larger, never piecemeal.

## Shadway house conventions (deliberate deviations from the Uber guide)

The repo was audited against the full guide in Aug 2026; these deviations are
intentional and consistent. Follow the repo, not the guide, on these:

- **Unexported top-level `var`/`const` are NOT `_`-prefixed** (`defaultBaseURL`,
  `maxWakes`). Don't add underscores.
- **Imports may use three groups**: stdlib | external | shadway modules. Don't
  collapse to two.
- **Test tables use `cases` and `tc`** (not `tests`/`tt`), with `want*` output
  fields but no `give` prefix on inputs. Small `mutate func(...)` fields in
  rows are accepted.
- **Plural internal package names** (`handlers`, `secrets`, `ids`,
  `migrations`) are accepted.
- The 99-char soft line limit is not enforced.
- **Frozen wire formats — do not "fix" these to match the guide**:
  `time.Duration` fields with json tags (`mandate.go` `Window` is inside the
  signed document; also `agent` directives and `ledger/trace.go`) serialize as
  integer nanoseconds, and the `Verdict`/`Boundary`/`VerificationPolicy` enums
  marshal as bare ints. Changing either is a signature/persistence migration,
  not a style edit.
- Generated code (`shadwayd/internal/api/gen`, `shadwayd/internal/storage/sqlcgen`)
  is exempt from all style rules.

## Errors

- Choosing an error declaration:
  - No matching needed, static message → `errors.New`
  - No matching needed, dynamic message → `fmt.Errorf`
  - Caller must match, static → exported top-level `var Err... = errors.New(...)`
  - Caller must match, dynamic → custom error type (suffix `Error`, matched with `errors.As`)
- Error variables: `ErrFoo` (exported) / `errFoo` (unexported). Custom types: `FooError`.
- Wrap with `fmt.Errorf("...: %w", err)` when callers should match the cause; `%v` to obfuscate it.
- Keep wrap context succinct: `"get user %q: %w"`, not `"failed to get user..."` — "failed to" piles up as errors percolate.
- **Handle each error once.** Never log-and-return. Either wrap and return, match and degrade gracefully, or log and degrade — pick one.
- Always use the comma-ok form of type assertions: `t, ok := i.(string)`.
- **Don't panic** in production code; return errors. Panics only for truly irrecoverable states or program init (`template.Must`). In tests, use `t.Fatal`, not panic.
- Call `os.Exit`/`log.Fatal` only in `main()`, at most once. Put logic in `func run() error` and have `main` do `if err := run(); err != nil { log.Fatal(err) }`.

## Concurrency

- Channels: size one or unbuffered. Any other size needs strong justification.
- **No fire-and-forget goroutines.** Every goroutine must have a stop signal and a way to wait for exit (`sync.WaitGroup` for many, `done` channel for one). Test with `go.uber.org/goleak`.
- No goroutines in `init()`. A package needing a background goroutine must expose an object with a `Close`/`Stop`/`Shutdown` method that signals stop and waits.
- Zero-value `sync.Mutex` is valid — `var mu sync.Mutex`, never `new(sync.Mutex)`. Keep the mutex as an unexported non-embedded field (embedding leaks Lock/Unlock into the API).
- Prefer `go.uber.org/atomic` over `sync/atomic` for type safety.

## Interfaces, types, structs

- Pass interfaces as values, never `*SomeInterface`.
- Verify interface compliance at compile time for exported types: `var _ http.Handler = (*Handler)(nil)`.
- **Avoid embedding types in public structs** — it leaks implementation details and freezes type evolution. Write delegate methods instead.
- When embedding is justified (unexported types, real benefit): embedded fields at the top of the struct, blank line before regular fields; never embed mutexes; embedding must not break the outer type's zero value.
- Copy slices and maps at boundaries: copy on receive if you store them, copy on return if they expose internal state.
- Start enums at one (`iota + 1`) unless the zero value is a meaningful default.
- Use `time.Time` for instants, `time.Duration` for periods. Never bare `int` delays. For serialized fields that can't use these, put the unit in the name (`IntervalMillis`) and use RFC 3339 for timestamps.
- Tag every field of structs marshaled to JSON/YAML: `json:"name"`.
- Avoid mutable globals — inject dependencies (e.g. a `now func() time.Time` field) instead of swapping package vars.
- Avoid `init()`. If unavoidable, it must be deterministic, order-independent, and free of I/O and global state access.
- Don't shadow built-in names (`error`, `string`, `len`, ...).

## Initialization

- Structs: always use field names (`User{FirstName: "John"}`); omit zero-value fields; `var user User` for all-zero structs; `&T{...}` over `new(T)`.
- Maps: `make(map[K]V, hint)` for programmatic population; literals for fixed contents.
- Slices: `var s []T` (nil is a valid empty slice); return `nil`, not `[]int{}`; check emptiness with `len(s) == 0`, never `s == nil`.
- Specify capacity where known: `make([]T, 0, size)`, `make(map[K]V, hint)`.
- Local variables: `:=` when set explicitly; `var` when the zero value is the point.
- Top-level: `var _s = F()` — omit the type unless it differs from the expression's type (`var _e error = F()` when F returns a concrete type).

## Naming and layout

- Prefix unexported top-level `var`/`const` with `_` (`_defaultPort`). Exception: error values use `err`/`Err`.
- Packages: lower-case, short, singular, no `util`/`common`/`shared`/`lib`.
- Two import groups: stdlib, then everything else (goimports default). Alias imports only when the package name doesn't match the import path's last element, or on conflict.
- File order: types/consts/vars, then `NewXYZ` constructors, then methods grouped by receiver, plain utilities last, exported before unexported.
- MixedCaps function names; test functions may use underscores (`TestFoo_EdgeCase`).
- Reduce nesting: handle errors/special cases first and return early or `continue`. No `else` when both branches just assign (`a := 10; if b { a = 100 }`).
- Reduce variable scope: `if err := f(); err != nil` when the result isn't needed after. Keep constants function-local unless shared.
- Group related declarations in `const (...)`/`var (...)`/`type (...)` blocks; don't group unrelated ones.
- Soft line-length limit: 99 characters.
- Annotate naked parameters: `printInfo("foo", true /* isLocal */)` — or better, replace bool params with custom types.
- Use raw string literals to avoid escaping: `` `unknown error:"test"` ``.
- Format strings declared outside `Printf` calls must be `const`. Custom printf-style functions end in `f` (`Wrapf`) so `go vet` can check them.

## Performance (hot paths)

- `strconv` over `fmt` for primitive conversions.
- Hoist repeated string-to-`[]byte` conversions out of loops.

## Patterns

- **Test tables** for repetitive test logic: slice named `tests`, case var `tt`, fields prefixed `give`/`want`, subtests via `t.Run`. Keep them simple — no conditional assertions, mock-selection flags, or functions inside the table; split complex cases into separate test functions. Every field used by every case.
- **Functional options** for constructors with growing optional arguments: an `Option` interface with an unexported `apply(*options)` method (not closures), `WithFoo(...)` constructors.

## Linting

Baseline linters: errcheck, goimports, revive, govet, staticcheck — run via
golangci-lint. Code should be clean under `go vet`.
