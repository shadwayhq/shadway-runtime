package ir_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/pb33f/libopenapi"
	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/frontend"
	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// contractPath locates the canonical contract relative to this package.
const contractPath = "../../../openapi/openapi.yaml"

// TestBuildContract compiles the real contract and checks that the derived SDK
// shape matches the product's intent: the resource tree, the event union, the
// nullable and expandable idioms, and the transport-facing security scheme.
func TestBuildContract(t *testing.T) {
	t.Parallel()

	doc, err := frontend.Load(contractPath)
	if err != nil {
		t.Fatalf("load contract: %v", err)
	}
	api, err := ir.Build(doc.Model)
	if err != nil {
		t.Fatalf("build IR: %v", err)
	}

	if api.APIVersion != "2026-08-12" {
		t.Errorf("APIVersion = %q, want 2026-08-12", api.APIVersion)
	}
	if api.Security.HeaderName != "Authorization" {
		t.Errorf("Security header = %q, want Authorization", api.Security.HeaderName)
	}
	// Every component schema becomes one SDK schema. Comparing against the
	// contract rather than a fixed total keeps this test from failing each time
	// an endpoint adds a schema, while still catching one dropped or duplicated.
	if got, want := len(api.Schemas), doc.Model.Components.Schemas.Len(); got != want {
		t.Errorf("schemas = %d, want %d (one per component schema)", got, want)
	}

	// mandates is a top-level resource with nested sub-resources.
	mandates := findResource(api.Resources, "mandates")
	if mandates == nil {
		t.Fatal("no mandates resource")
	}
	for _, child := range []string{"events", "facts", "amendments", "commitments", "evidence"} {
		if findResource(mandates.Children, child) == nil {
			t.Errorf("mandates has no %q sub-resource", child)
		}
	}

	// Every mutation is idempotent; the mandate event stream is a stream op.
	create := findOperation(mandates, "create")
	if create == nil || !create.Idempotent {
		t.Error("mandates.create must be an idempotent mutation")
	}
	list := findOperation(mandates, "list")
	if list == nil || list.Pagination == nil {
		t.Error("mandates.list must be cursor-paginated")
	}
	stream := findOperation(findResource(mandates.Children, "events"), "stream")
	if stream == nil || stream.Stream == nil {
		t.Error("mandates.events.stream must be a streaming operation")
	}

	assertEventUnion(t, api)
	assertExpandable(t, api)
	assertNullableTimestamp(t, api)
}

func assertEventUnion(t *testing.T, api *ir.API) {
	t.Helper()
	event := findSchema(api, "Event")
	if event == nil || event.Kind != ir.KindUnion {
		t.Fatal("Event must be a union")
	}
	if event.Discriminator == nil || event.Discriminator.PropertyName != "type" {
		t.Fatal("Event union must be discriminated by `type`")
	}
	if got := len(event.Discriminator.Mapping); got != 22 {
		t.Errorf("Event discriminator has %d mappings, want 22", got)
	}
}

func assertExpandable(t *testing.T, api *ir.API) {
	t.Helper()
	exp := findSchema(api, "ExpandableApproval")
	if exp == nil || exp.Kind != ir.KindUnion {
		t.Fatal("ExpandableApproval must be an (untagged) union")
	}
	if exp.Discriminator != nil {
		t.Error("ExpandableApproval must be untagged (JSON-type dispatch)")
	}
	if !exp.Nullable {
		t.Error("ExpandableApproval must be nullable")
	}
	if got := len(exp.Variants); got != 2 {
		t.Errorf("ExpandableApproval has %d variants, want 2 (id, object)", got)
	}
}

func assertNullableTimestamp(t *testing.T, api *ir.API) {
	t.Helper()
	nt := findSchema(api, "NullableTimestamp")
	if nt == nil {
		t.Fatal("no NullableTimestamp schema")
	}
	if !nt.Nullable {
		t.Error("NullableTimestamp must be nullable")
	}
	if nt.Kind != ir.KindDateTime && nt.Kind != ir.KindRef {
		t.Errorf("NullableTimestamp resolves to kind %v, want a timestamp", nt.Kind)
	}
}

// TestMatrixRejects proves generation fails on constructs outside the capability
// matrix, rather than emitting a degraded type.
func TestMatrixRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		schema string
		want   string
	}{
		{
			name:   "anyOf",
			schema: "anyOf:\n  - type: string\n  - type: integer",
			want:   "anyOf",
		},
		{
			name:   "oneOf two objects without discriminator",
			schema: "oneOf:\n  - {type: object, properties: {a: {type: string}}}\n  - {type: object, properties: {b: {type: string}}}",
			want:   "discriminator",
		},
		{
			name:   "nullable keyword",
			schema: "type: string\nnullable: true",
			want:   "nullable",
		},
		{
			name:   "patternProperties",
			schema: "type: object\npatternProperties:\n  \"^x-\": {type: string}",
			want:   "patternProperties",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := buildSchema(t, tc.schema)
			if err == nil {
				t.Fatalf("expected error mentioning %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

// TestMatrixAccepts proves the deliberately supported shapes build cleanly.
func TestMatrixAccepts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		schema string
	}{
		{"empty schema is any", "{}"},
		{"nullable via type array", "type: [string, 'null']"},
		{"string value union", "oneOf:\n  - {type: string, const: '*'}\n  - {type: string, enum: [a, b]}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := buildSchema(t, tc.schema); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// Helpers.

// buildSchema wraps a schema fragment in a minimal contract, builds the IR, and
// returns the schema named T so a single construct can be exercised in isolation.
func buildSchema(t *testing.T, fragment string) (*ir.Schema, error) {
	t.Helper()
	spec := "openapi: 3.1.2\n" +
		"info: {title: t, version: v}\n" +
		"security: [{apiKey: []}]\n" +
		"paths: {}\n" +
		"components:\n" +
		"  securitySchemes:\n" +
		"    apiKey: {type: http, scheme: bearer}\n" +
		"  schemas:\n" +
		"    T:\n" +
		"      " + strings.ReplaceAll(fragment, "\n", "\n      ") + "\n"
	doc, err := libopenapi.NewDocument([]byte(spec))
	if err != nil {
		t.Fatalf("parse mini spec: %v", err)
	}
	model, errs := doc.BuildV3Model()
	if errs != nil {
		t.Fatalf("build mini model: %v", errs)
	}
	api, err := ir.Build(&model.Model)
	if err != nil {
		return nil, err
	}
	return findSchema(api, "T"), nil
}

func findResource(resources []*ir.Resource, name string) *ir.Resource {
	for _, r := range resources {
		if r.Name == name {
			return r
		}
	}
	return nil
}

func findOperation(r *ir.Resource, method string) *ir.Operation {
	if r == nil {
		return nil
	}
	for _, o := range r.Operations {
		if o.SDKMethod == method {
			return o
		}
	}
	return nil
}

func findSchema(api *ir.API, name string) *ir.Schema {
	for _, s := range api.Schemas {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// TestBuildIsDeterministic guards against map-iteration order leaking into the
// IR. Go randomizes map ranging on every execution, so building the same
// contract several times in one process exercises different orders; the derived
// operation sequence must not move. If it does, the generated SDK churns on
// every regeneration and the golden-diff CI is worthless.
func TestBuildIsDeterministic(t *testing.T) {
	t.Parallel()

	doc, err := frontend.Load(contractPath)
	if err != nil {
		t.Fatalf("load contract: %v", err)
	}

	var want []string
	for i := range 8 {
		api, err := ir.Build(doc.Model)
		if err != nil {
			t.Fatalf("build IR: %v", err)
		}
		got := operationIDs(api.Resources)
		if i == 0 {
			want = got
			continue
		}
		if !slices.Equal(got, want) {
			t.Fatalf("operation order changed between builds:\nfirst: %v\nbuild %d: %v", want, i, got)
		}
	}
}

// operationIDs returns every operation id in resource-tree order, depth-first —
// the same walk the renderers use to flatten operations.
func operationIDs(resources []*ir.Resource) []string {
	var out []string
	var walk func(r *ir.Resource)
	walk = func(r *ir.Resource) {
		for _, op := range r.Operations {
			out = append(out, op.ID)
		}
		for _, c := range r.Children {
			walk(c)
		}
	}
	for _, r := range resources {
		walk(r)
	}
	return out
}
