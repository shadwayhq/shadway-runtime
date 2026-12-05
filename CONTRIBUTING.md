# Contributing to Shadway

Thanks for your interest. This guide explains how the repository is organized
and what a pull request needs before review.

## The rule every change keeps

The model proposes an action. The gateway decides whether it may run. The
channel that executes it holds the credentials. A change that lets model output
authorize an action, read a credential, or bypass the ledger isn't accepted,
however useful the feature is.

## Before you start

- For a bug, open an issue with a minimal reproduction.
- For a feature or a design change, open an issue first so you can agree on the
  approach before you write code.
- For a security problem, follow [`SECURITY.md`](SECURITY.md). Don't open a
  public issue.

## Development setup

You need Go 1.26 or later. Database integration tests also need PostgreSQL 16;
they skip when `SHADWAYD_TEST_DATABASE_URL` isn't set.

The repository contains several Go modules. `go.work` resolves them against
local source for editing. The `Makefile` builds each module with `GOWORK=off`,
so every module must also build on its own.

Before you open a pull request, run:

```sh
gofmt -l .     # must print nothing
make build
make vet
make guard
make test
```

If you change the scheduler or recovery behavior, also run
`make test-recovery`.

## Code conventions

- Go code follows the [Uber Go Style Guide](https://github.com/uber-go/guide),
  with the house deviations listed in
  [`.claude/skills/shadway-go-style/SKILL.md`](.claude/skills/shadway-go-style/SKILL.md).
- Comments explain why: the intent, the invariant being protected, or the
  trade-off. Don't restate what the code does.
- Tests are table-driven and prove contracts. The tamper tests in
  [`mandate_test.go`](mandate_test.go) show the expected style.
- Code inside `agent.Run` follows the DBOS workflow rules: all I/O happens in
  steps, and the workflow body never branches on the wall clock, randomness, or
  map iteration order.
- The core module names capabilities, such as `email.send`, never vendors.
  Vendor code lives in its own module under `providers/` or `shadwayd/`.
- Don't hand-edit generated code. Change the source, such as
  `openapi/openapi.yaml` or a `.sql` query, and run `make generate`.
- The public API is defined in [`openapi/openapi.yaml`](openapi/openapi.yaml).
  Read [`openapi/README.md`](openapi/README.md) before you change it.

## Pull requests

- Keep each pull request focused on one change.
- Explain the behavior change and why it's safe.
- Add tests for new behavior and for every bug you fix.
- Schema changes need a new Atlas migration. See
  [`docs/MIGRATIONS.md`](docs/MIGRATIONS.md).

By contributing, you agree that your contributions are licensed under the
[Apache License 2.0](LICENSE).
