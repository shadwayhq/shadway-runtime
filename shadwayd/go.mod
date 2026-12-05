module github.com/shadwayhq/shadway-runtime/shadwayd

// shadwayd is the canonical hosted control plane: the standalone composition
// root that serves the public OpenAPI contract on top of the Shadway runtime.
// It is a SEPARATE module from the core so the core's strict dependency guard
// stays intact — shadwayd may take the infrastructure dependencies a real
// service needs (Postgres driver, the generated server runtime), while vendor
// model and provider SDKs stay out, isolated in their own nested modules and
// reached only through the runtime's injected interfaces.
go 1.26.0

toolchain go1.26.9

// The core is unpublished during the monorepo phase; resolve it from the parent
// directory. go.work handles this for local development; the replace keeps
// `GOWORK=off` module-scoped builds (the CI/Make discipline) working too.
replace github.com/shadwayhq/shadway-runtime => ../

require (
	github.com/jackc/pgx/v5 v5.10.0
	github.com/oapi-codegen/runtime v1.6.0
	github.com/pb33f/libopenapi v0.38.7
	github.com/pb33f/libopenapi-validator v0.14.0
	github.com/shadwayhq/shadway-runtime v0.1.0
	github.com/shadwayhq/shadway-runtime/providers/browser v0.1.0
	github.com/shadwayhq/shadway-runtime/providers/email v0.1.0
	github.com/shadwayhq/shadway-runtime/providers/mailbox v0.1.0
	github.com/shadwayhq/shadway-runtime/providers/phone v0.1.0
	github.com/shadwayhq/shadway-runtime/providers/research v0.1.0
	github.com/shadwayhq/shadway-runtime/providers/sms v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/auth/clerk v0.1.0
)

require github.com/dslipak/pdf v0.0.2

require (
	cloud.google.com/go v0.123.0 // indirect
	cloud.google.com/go/auth v0.20.0 // indirect
	cloud.google.com/go/auth/oauth2adapt v0.2.8 // indirect
	cloud.google.com/go/compute/metadata v0.9.0 // indirect
	cloud.google.com/go/iam v1.11.0 // indirect
	cloud.google.com/go/kms v1.33.0 // indirect
	cloud.google.com/go/longrunning v1.2.0 // indirect
	github.com/Metronome-Industries/metronome-go/v3 v3.12.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/clerk/clerk-sdk-go/v2 v2.7.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/go-jose/go-jose/v3 v3.0.5 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/s2a-go v0.1.9 // indirect
	github.com/googleapis/enterprise-certificate-proxy v0.3.17 // indirect
	github.com/googleapis/gax-go/v2 v2.23.0 // indirect
	github.com/stripe/stripe-go/v86 v86.4.2 // indirect
	github.com/tidwall/gjson v1.18.0 // indirect
	github.com/tidwall/match v1.1.1 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc v0.67.0 // indirect
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.69.0 // indirect
	go.opentelemetry.io/otel v1.44.0 // indirect
	go.opentelemetry.io/otel/metric v1.44.0 // indirect
	go.opentelemetry.io/otel/trace v1.44.0 // indirect
	golang.org/x/crypto v0.56.0 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/time v0.15.0 // indirect
	google.golang.org/api v0.287.1 // indirect
	google.golang.org/genproto v0.0.0-20260319201613-d00831a3d3e7 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20260630182238-925bb5da69e7 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260630182238-925bb5da69e7 // indirect
	google.golang.org/grpc v1.83.2 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

require (
	github.com/apapsch/go-jsonmerge/v2 v2.0.0 // indirect
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/basgys/goxml2json v1.1.1-0.20231018121955-e66ee54ceaad // indirect
	github.com/buger/jsonparser v1.1.2 // indirect
	github.com/dbos-inc/dbos-transact-golang v1.0.0
	github.com/dprotaso/go-yit v0.0.0-20220510233725-9ba8df137936 // indirect
	github.com/getkin/kin-openapi v0.142.0 // indirect
	github.com/go-openapi/jsonpointer v0.23.2 // indirect
	github.com/go-openapi/swag/jsonname v0.26.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/jackc/pgerrcode v0.0.0-20250907135507-afb5586c32a6 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/oapi-codegen/oapi-codegen/v2 v2.8.0 // indirect
	github.com/oasdiff/yaml v0.1.1 // indirect
	github.com/oasdiff/yaml3 v0.0.14 // indirect
	github.com/pb33f/jsonpath v0.8.2 // indirect
	github.com/pb33f/ordered-map/v2 v2.3.1 // indirect
	github.com/robfig/cron/v3 v3.0.1 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.2 // indirect
	github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/billing/stripe v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/keys/gcpkms v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/models/anthropic v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd/models/typesafe v0.1.0
	github.com/speakeasy-api/jsonpath v0.6.3 // indirect
	github.com/speakeasy-api/openapi v1.24.0 // indirect
	github.com/vmware-labs/yaml-jsonpath v0.3.2 // indirect
	go.yaml.in/yaml/v3 v3.0.4 // indirect
	go.yaml.in/yaml/v4 v4.0.0-rc.6 // indirect
	golang.org/x/mod v0.38.0 // indirect
	golang.org/x/net v0.58.0
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/text v0.41.0 // indirect
	golang.org/x/tools v0.48.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

tool github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen

replace github.com/shadwayhq/shadway-runtime/shadwayd/keys/gcpkms => ./keys/gcpkms

replace github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome => ./billing/metronome

replace github.com/shadwayhq/shadway-runtime/shadwayd/billing/stripe => ./billing/stripe

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/anthropic => ./models/anthropic

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter => ./models/openrouter

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope => ./models/dashscope

replace github.com/shadwayhq/shadway-runtime/shadwayd/models/typesafe => ./models/typesafe

// The provider modules stay nested and unpublished; resolve them from the
// monorepo. shadwayd binds them only in its composition root (internal/app and
// the emailbind/mailboxbind confinement packages), keeping the vendor SDKs out
// of every other package.
replace github.com/shadwayhq/shadway-runtime/providers/browser => ../providers/browser

replace github.com/shadwayhq/shadway-runtime/providers/email => ../providers/email

replace github.com/shadwayhq/shadway-runtime/providers/mailbox => ../providers/mailbox

replace github.com/shadwayhq/shadway-runtime/providers/phone => ../providers/phone

replace github.com/shadwayhq/shadway-runtime/providers/research => ../providers/research

replace github.com/shadwayhq/shadway-runtime/providers/sms => ../providers/sms

replace github.com/shadwayhq/shadway-runtime/shadwayd/auth/clerk => ./auth/clerk

require github.com/nyaruka/phonenumbers/v2 v2.0.6
