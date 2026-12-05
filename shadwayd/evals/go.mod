module github.com/shadwayhq/shadway-runtime/shadwayd/evals

// The evals are a separate module so the dependencies only a model-in-the-loop
// run needs (the SQLite DBOS driver for isolated per-trial state) never enter
// the service's module graph. Nothing here ships; every file builds only under
// the eval tag.
go 1.26.0

toolchain go1.26.9

replace github.com/shadwayhq/shadway-runtime => ../../

replace github.com/shadwayhq/shadway-runtime/shadwayd => ../

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter => ../models/openrouter

// The runtime imports these modules; without the same replaces the eval
// module resolves them from a remote that does not exist.
replace github.com/shadwayhq/shadway-runtime/shadwayd/keys/gcpkms => ../keys/gcpkms

replace github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome => ../billing/metronome

replace github.com/shadwayhq/shadway-runtime/shadwayd/billing/stripe => ../billing/stripe

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/anthropic => ../models/anthropic

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope => ../models/dashscope

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/typesafe => ../models/typesafe

replace github.com/shadwayhq/shadway-runtime/providers/browser => ../../providers/browser

replace github.com/shadwayhq/shadway-runtime/providers/email => ../../providers/email

replace github.com/shadwayhq/shadway-runtime/providers/mailbox => ../../providers/mailbox

replace github.com/shadwayhq/shadway-runtime/providers/phone => ../../providers/phone

replace github.com/shadwayhq/shadway-runtime/providers/research => ../../providers/research

replace github.com/shadwayhq/shadway-runtime/providers/sms => ../../providers/sms

replace github.com/shadwayhq/shadway-runtime/shadwayd/auth/clerk => ../auth/clerk

require (
	github.com/dbos-inc/dbos-transact-golang v1.4.0
	github.com/shadwayhq/shadway-runtime v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter v0.1.0
)

require (
	github.com/apapsch/go-jsonmerge/v2 v2.0.0 // indirect
	github.com/dslipak/pdf v0.0.2 // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/jackc/pgerrcode v0.0.0-20250907135507-afb5586c32a6 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.10.0 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/mattn/go-isatty v0.0.23 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/nyaruka/phonenumbers/v2 v2.0.6 // indirect
	github.com/oapi-codegen/runtime v1.6.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/robfig/cron/v3 v3.0.1 // indirect
	github.com/shadwayhq/shadway-runtime/providers/browser v0.1.0 // indirect
	github.com/shadwayhq/shadway-runtime/providers/phone v0.1.0 // indirect
	golang.org/x/net v0.58.0 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/text v0.41.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
	modernc.org/libc v1.74.3 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
	modernc.org/sqlite v1.54.0 // indirect
)
