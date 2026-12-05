// sdkgen compiles the canonical OpenAPI contract into Shadway's official SDKs.
// It is a separate module so libopenapi and the rendering toolchain stay out of
// the core SDK's dependency graph, exactly as shadwayd and the providers are
// isolated. CI builds it with GOWORK=off like every other module.
module github.com/shadwayhq/shadway-runtime/sdkgen

go 1.25.7

toolchain go1.26.9

require (
	github.com/pb33f/libopenapi v0.38.7
	go.yaml.in/yaml/v4 v4.0.0-rc.6
)

require (
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/buger/jsonparser v1.1.2 // indirect
	github.com/pb33f/jsonpath v0.8.2 // indirect
	github.com/pb33f/ordered-map/v2 v2.3.1 // indirect
	golang.org/x/sync v0.22.0 // indirect
)
