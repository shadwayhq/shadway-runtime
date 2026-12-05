package typescript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

func TestCasing(t *testing.T) {
	cases := []struct {
		in         string
		wantCamel  string
		wantPascal string
	}{
		// Inputs are wire snake_case; camel/pascal never see a PascalCase type name
		// (those are referenced verbatim by the renderers, not run through camel).
		{"created_at", "createdAt", "CreatedAt"},
		{"next_cursor", "nextCursor", "NextCursor"},
		{"id", "id", "Id"},
		{"mandate_id", "mandateId", "MandateId"},
		{"authority_version", "authorityVersion", "AuthorityVersion"},
	}
	for _, tc := range cases {
		if got := camel(tc.in); got != tc.wantCamel {
			t.Errorf("camel(%q) = %q, want %q", tc.in, got, tc.wantCamel)
		}
		if got := pascal(tc.in); got != tc.wantPascal {
			t.Errorf("pascal(%q) = %q, want %q", tc.in, got, tc.wantPascal)
		}
	}
}

func TestTypeExpr(t *testing.T) {
	cases := []struct {
		name string
		in   *ir.Schema
		want string
	}{
		{"string", &ir.Schema{Kind: ir.KindString}, "string"},
		{"nullable string", &ir.Schema{Kind: ir.KindString, Nullable: true}, "string | null"},
		{"datetime is Date", &ir.Schema{Kind: ir.KindDateTime}, "Date"},
		{"date is string", &ir.Schema{Kind: ir.KindDate}, "string"},
		{"integer is number", &ir.Schema{Kind: ir.KindInteger}, "number"},
		{"ref by name", &ir.Schema{Kind: ir.KindRef, Ref: "Mandate"}, "Mandate"},
		{"any is unknown", &ir.Schema{Kind: ir.KindAny}, "unknown"},
		{"binary", &ir.Schema{Kind: ir.KindBinary}, "Blob | Uint8Array"},
		{
			"open enum",
			&ir.Schema{Kind: ir.KindEnum, EnumValues: []string{"a", "b"}},
			`"a" | "b" | (string & {})`,
		},
		{
			"array of refs",
			&ir.Schema{Kind: ir.KindArray, Items: &ir.Schema{Kind: ir.KindRef, Ref: "Fact"}},
			"Fact[]",
		},
		{
			"array of union needs parens",
			&ir.Schema{Kind: ir.KindArray, Items: &ir.Schema{
				Kind:     ir.KindUnion,
				Variants: []*ir.Schema{{Kind: ir.KindRef, Ref: "A"}, {Kind: ir.KindRef, Ref: "B"}},
			}},
			"(A | B)[]",
		},
		{
			"map of strings",
			&ir.Schema{Kind: ir.KindMap, AdditionalProperties: &ir.Schema{Kind: ir.KindString}},
			"{ [key: string]: string }",
		},
		{
			"untagged nullable union",
			&ir.Schema{
				Kind:     ir.KindUnion,
				Nullable: true,
				Variants: []*ir.Schema{{Kind: ir.KindRef, Ref: "ApprovalID"}, {Kind: ir.KindRef, Ref: "Approval"}},
			},
			"ApprovalID | Approval | null",
		},
	}
	for _, tc := range cases {
		if got := typeExpr(tc.in); got != tc.want {
			t.Errorf("%s: typeExpr = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestOpenDiscriminatedUnion checks a tagged union renders as a Known/Unknown pair
// with the open discriminator, so an unrecognized tag never breaks the type.
func TestOpenDiscriminatedUnion(t *testing.T) {
	schema := &ir.Schema{
		Name:          "Event",
		Kind:          ir.KindUnion,
		Discriminator: &ir.Discriminator{PropertyName: "type"},
		Variants: []*ir.Schema{
			{Kind: ir.KindRef, Ref: "MandateCreatedEvent"},
			{Kind: ir.KindRef, Ref: "MandateAmendedEvent"},
		},
	}
	out := renderModels(&ir.API{Schemas: []*ir.Schema{schema}})
	for _, want := range []string{
		"export type Event = KnownEvent | UnknownEvent;",
		"export type KnownEvent =",
		"| MandateCreatedEvent",
		"| MandateAmendedEvent;",
		"export interface UnknownEvent {",
		"type: string & {};",
		"[key: string]: unknown;",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("models output missing %q\n---\n%s", want, out)
		}
	}
}

// TestInboundCodecRemapsAndHydrates checks the response codec renames snake_case to
// camelCase, hydrates a timestamp to Date, and spread-guards an optional field so an
// absent value never becomes an explicit undefined (exactOptionalPropertyTypes).
func TestInboundCodecRemapsAndHydrates(t *testing.T) {
	schema := &ir.Schema{
		Name: "Widget",
		Kind: ir.KindObject,
		Fields: []*ir.Field{
			{Name: "id", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
			{Name: "created_at", Schema: &ir.Schema{Kind: ir.KindDateTime}, Required: true},
			{Name: "note", Schema: &ir.Schema{Kind: ir.KindString}, Required: false},
		},
	}
	out := renderCodecs(&ir.API{Schemas: []*ir.Schema{schema}})
	for _, want := range []string{
		"export const widgetInbound = z",
		"created_at: z.string().transform((v) => new Date(v))",
		"note: z.string().optional()",
		// Optional fields force statement form: build then conditionally assign,
		// which avoids both an explicit undefined and a linted spread.
		".transform((o) => {",
		"const out: models.Widget = {",
		"createdAt: o.created_at,",
		`if (o.note !== undefined) out["note"] = o.note;`,
		"return out;",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("inbound codec missing %q\n---\n%s", want, out)
		}
	}
}

// TestOutboundCodecIsStrictAndEncodes checks the request codec validates strictly
// (catching unknown developer keys) and encodes camelCase back to snake_case.
func TestOutboundCodecIsStrictAndEncodes(t *testing.T) {
	schema := &ir.Schema{
		Name: "WidgetCreateParams",
		Kind: ir.KindObject,
		Fields: []*ir.Field{
			{Name: "agent_id", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
			{Name: "created_at", Schema: &ir.Schema{Kind: ir.KindDateTime}, Required: true},
		},
	}
	out := renderCodecs(&ir.API{Schemas: []*ir.Schema{schema}})
	for _, want := range []string{
		"export const widgetCreateParamsOutbound = z",
		"agentId: z.string(),",
		// z.object keys are camelCase (developer-facing); the transform emits wire keys.
		"createdAt: z.date().transform((v) => v.toISOString())",
		".strict()",
		"agent_id: o.agentId,",
		"created_at: o.createdAt,",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("outbound codec missing %q\n---\n%s", want, out)
		}
	}
}

// TestAllOfFlattensInCodec checks an allOf composition flattens its members' fields
// into one object codec (rather than intersecting separate codecs), following refs.
func TestAllOfFlattensInCodec(t *testing.T) {
	api := &ir.API{Schemas: []*ir.Schema{
		{Name: "Base", Kind: ir.KindObject, Fields: []*ir.Field{
			{Name: "id", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
		}},
		{Name: "Widget", Kind: ir.KindAllOf, AllOf: []*ir.Schema{
			{Kind: ir.KindRef, Ref: "Base"},
			{Kind: ir.KindObject, Fields: []*ir.Field{
				{Name: "widget_kind", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
			}},
		}},
	}}
	out := renderCodecs(api)
	// The flattened Widget codec must carry both the inherited and own fields.
	if !strings.Contains(out, "export const widgetInbound = z") {
		t.Fatalf("no widgetInbound codec\n%s", out)
	}
	for _, want := range []string{"id: z.string(),", "widget_kind: z.string(),", "widgetKind: o.widget_kind,"} {
		if !strings.Contains(out, want) {
			t.Errorf("allOf codec missing %q", want)
		}
	}
}

// TestRenderWritesFiles is the end-to-end check: a tiny API renders all four files
// with the generated header and the recorded provenance.
func TestRenderWritesFiles(t *testing.T) {
	api := &ir.API{
		Title:      "Shadway",
		APIVersion: "2026-08-12",
		Resources: []*ir.Resource{{
			Name: "widgets", FullName: "widgets",
			Operations: []*ir.Operation{{
				ID: "getWidget", SDKMethod: "get", HTTPMethod: "GET",
				Path:    "/v1/widgets/{widget_id}",
				Success: &ir.Response{Status: "200", Body: &ir.Body{Kind: ir.BodyJSON, ContentType: "application/json"}},
			}},
		}},
		Schemas: []*ir.Schema{{Name: "Widget", Kind: ir.KindObject, Fields: []*ir.Field{
			{Name: "id", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
		}}},
	}
	dir := t.TempDir()
	if err := Render(api, GenInfo{GeneratorVersion: "test", SpecSHA: "abc123"}, dir); err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, name := range []string{"models.ts", "codecs.ts", "operations.ts", "sdkgen.lock"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if name != "sdkgen.lock" && !strings.HasPrefix(string(data), generatedHeader) {
			t.Errorf("%s missing generated header", name)
		}
	}
	ops, err := os.ReadFile(filepath.Join(dir, "operations.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`getWidget: {`,
		`method: "GET",`,
		`path: "/v1/widgets/{widget_id}",`,
		`pathParams: ["widget_id"],`,
	} {
		if !strings.Contains(string(ops), want) {
			t.Errorf("operations.ts missing %q", want)
		}
	}
	lock, err := os.ReadFile(filepath.Join(dir, "sdkgen.lock"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"specSHA256": "abc123"`, `"generatorVersion": "test"`, `"apiVersion": "2026-08-12"`} {
		if !strings.Contains(string(lock), want) {
			t.Errorf("sdkgen.lock missing %q", want)
		}
	}
}
