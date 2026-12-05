module github.com/shadwayhq/shadway-runtime/providers/browser

// The browser provider: capability "browser" for the Shadway SDK, built to the
// provider standard (../README.md). It durably places browser runs and exposes
// the vendor-neutral browser-compute surface the runtime's run loop drives.
// Dependencies are the core SDK and the standard library — nothing else. The
// vendor wrapped by internal/steel is an implementation detail this module can
// shed without changing its public surface; a hand-written stdlib HTTP client
// keeps it that way (no vendor SDK dependency to unwind at exit).
go 1.25.0

toolchain go1.26.9

// Resolve the sibling core module during development in the standalone Shadway
// repository. Published provider releases replace this with a tagged require.
replace github.com/shadwayhq/shadway-runtime => ../..

require github.com/shadwayhq/shadway-runtime v0.1.0

require (
	github.com/dbos-inc/dbos-transact-golang v1.0.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/jackc/pgerrcode v0.0.0-20250907135507-afb5586c32a6 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.10.0 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/robfig/cron/v3 v3.0.1 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/text v0.40.0 // indirect
)
