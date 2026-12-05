module github.com/shadwayhq/shadway-runtime/shadwayd/auth/clerk

go 1.26.0

toolchain go1.26.9

replace github.com/shadwayhq/shadway-runtime/shadwayd => ../..

require (
	github.com/clerk/clerk-sdk-go/v2 v2.7.0
	github.com/go-jose/go-jose/v3 v3.0.5
	github.com/shadwayhq/shadway-runtime/shadwayd v0.1.0
)

require golang.org/x/crypto v0.56.0 // indirect
