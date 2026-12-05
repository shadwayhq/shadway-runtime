package golang

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

func TestExportedName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"created_at", "CreatedAt"},
		{"mandate_id", "MandateID"},
		{"id", "ID"},
		{"url", "URL"},
		{"next_cursor", "NextCursor"},
		{"api_key_id", "APIKeyID"},
		{"mandate.created", "MandateCreated"},
	}
	for _, tc := range cases {
		if got := exportedName(tc.in); got != tc.want {
			t.Errorf("exportedName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFieldType(t *testing.T) {
	cases := []struct {
		name string
		in   *ir.Field
		want string
	}{
		{"required string", &ir.Field{Name: "id", Schema: &ir.Schema{Kind: ir.KindString}, Required: true}, "string"},
		{"optional string is pointer", &ir.Field{Name: "note", Schema: &ir.Schema{Kind: ir.KindString}}, "*string"},
		{"nullable required is pointer", &ir.Field{Name: "at", Schema: &ir.Schema{Kind: ir.KindDateTime, Nullable: true}, Required: true}, "*time.Time"},
		{"required datetime", &ir.Field{Name: "at", Schema: &ir.Schema{Kind: ir.KindDateTime}, Required: true}, "time.Time"},
		{"required ref", &ir.Field{Name: "m", Schema: &ir.Schema{Kind: ir.KindRef, Ref: "Mandate"}, Required: true}, "Mandate"},
		{"optional slice stays unwrapped", &ir.Field{Name: "xs", Schema: &ir.Schema{Kind: ir.KindArray, Items: &ir.Schema{Kind: ir.KindString}}}, "[]string"},
		{"optional map stays unwrapped", &ir.Field{Name: "m", Schema: &ir.Schema{Kind: ir.KindMap, AdditionalProperties: &ir.Schema{Kind: ir.KindString}}}, "map[string]string"},
		{"integer is int64", &ir.Field{Name: "n", Schema: &ir.Schema{Kind: ir.KindInteger}, Required: true}, "int64"},
	}
	for _, tc := range cases {
		if got := fieldType(tc.in); got != tc.want {
			t.Errorf("%s: fieldType = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestJSONTag(t *testing.T) {
	req := jsonTag(&ir.Field{Name: "created_at", Required: true})
	if req != "`json:\"created_at\"`" {
		t.Errorf("required tag = %s", req)
	}
	opt := jsonTag(&ir.Field{Name: "note"})
	if opt != "`json:\"note,omitempty\"`" {
		t.Errorf("optional tag = %s", opt)
	}
}

func TestEnumRendersOpenStringType(t *testing.T) {
	api := &ir.API{Schemas: []*ir.Schema{
		{Name: "MandateStatus", Kind: ir.KindEnum, EnumValues: []string{"created", "waiting_external"}},
	}}
	out := renderModels(api)
	for _, want := range []string{
		"type MandateStatus string",
		`MandateStatusCreated MandateStatus = "created"`,
		`MandateStatusWaitingExternal MandateStatus = "waiting_external"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("enum output missing %q\n%s", want, out)
		}
	}
}

// TestDiscriminatedUnion checks the tagged union renders as an envelope-embedding
// struct with a payload interface and a dispatching UnmarshalJSON, and that an
// unrecognized tag is preserved rather than rejected.
func TestDiscriminatedUnion(t *testing.T) {
	api := &ir.API{Schemas: []*ir.Schema{
		{Name: "EventType", Kind: ir.KindEnum, EnumValues: []string{"a.created", "a.updated"}},
		{Name: "EventBase", Kind: ir.KindObject, Fields: []*ir.Field{
			{Name: "id", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
		}},
		{Name: "CreatedData", Kind: ir.KindObject, Fields: []*ir.Field{
			{Name: "value", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
		}},
		{Name: "UpdatedData", Kind: ir.KindObject, Fields: []*ir.Field{
			{Name: "delta", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
		}},
		{Name: "ACreated", Kind: ir.KindAllOf, AllOf: []*ir.Schema{
			{Kind: ir.KindRef, Ref: "EventBase"},
			{Kind: ir.KindObject, Fields: []*ir.Field{
				{Name: "type", Schema: &ir.Schema{Kind: ir.KindConst, Const: "a.created"}, Required: true},
				{Name: "data", Schema: &ir.Schema{Kind: ir.KindRef, Ref: "CreatedData"}, Required: true},
			}},
		}},
		{Name: "AUpdated", Kind: ir.KindAllOf, AllOf: []*ir.Schema{
			{Kind: ir.KindRef, Ref: "EventBase"},
			{Kind: ir.KindObject, Fields: []*ir.Field{
				{Name: "type", Schema: &ir.Schema{Kind: ir.KindConst, Const: "a.updated"}, Required: true},
				{Name: "data", Schema: &ir.Schema{Kind: ir.KindRef, Ref: "UpdatedData"}, Required: true},
			}},
		}},
		{Name: "Event", Kind: ir.KindUnion,
			Discriminator: &ir.Discriminator{PropertyName: "type", Mapping: map[string]string{
				"a.created": "ACreated",
				"a.updated": "AUpdated",
			}},
			Variants: []*ir.Schema{
				{Kind: ir.KindRef, Ref: "ACreated"},
				{Kind: ir.KindRef, Ref: "AUpdated"},
			},
		},
	}}
	out := renderModels(api)
	for _, want := range []string{
		"type EventData interface",
		"func (*CreatedData) isEventData() {}",
		"func (*UpdatedData) isEventData() {}",
		"type eventEnvelope struct {",
		"Type EventType `json:\"type\"`",
		"type Event struct {",
		"eventEnvelope",
		"Data EventData `json:\"data,omitempty\"`",
		"func (e *Event) UnmarshalJSON(b []byte) error {",
		`case "a.created":`,
		"var d CreatedData",
		"e.unknownData = wrap.Data",
		"func (e Event) IsKnown() bool",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("union output missing %q\n---\n%s", want, out)
		}
	}
	// The variant schemas must not be emitted as standalone types; the union subsumes them.
	if strings.Contains(out, "type ACreated struct") {
		t.Errorf("variant ACreated should not be a standalone type\n%s", out)
	}
}

// TestUntaggedUnionIDOrObject checks the expandable id-or-object shape renders as a
// two-pointer struct with JSON base-kind dispatch.
func TestUntaggedUnionIDOrObject(t *testing.T) {
	api := &ir.API{Schemas: []*ir.Schema{
		{Name: "ApprovalID", Kind: ir.KindString},
		{Name: "Approval", Kind: ir.KindObject, Fields: []*ir.Field{
			{Name: "id", Schema: &ir.Schema{Kind: ir.KindString}, Required: true},
		}},
		{Name: "ExpandableApproval", Kind: ir.KindUnion, Nullable: true, Variants: []*ir.Schema{
			{Kind: ir.KindRef, Ref: "ApprovalID"},
			{Kind: ir.KindRef, Ref: "Approval"},
		}},
	}}
	out := renderModels(api)
	for _, want := range []string{
		"type ExpandableApproval struct {",
		"ID *ApprovalID",
		"Approval *Approval",
		"func (u *ExpandableApproval) UnmarshalJSON(b []byte) error {",
		"if trimmed[0] == '\"' {",
		"func (u ExpandableApproval) MarshalJSON() ([]byte, error) {",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("untagged union output missing %q\n---\n%s", want, out)
		}
	}
}

// TestStringUnionIsAlias checks a union of a named string type and literal constants
// (EventType | "*") renders as an alias to that named type, not a struct.
func TestStringUnionIsAlias(t *testing.T) {
	api := &ir.API{Schemas: []*ir.Schema{
		{Name: "EventType", Kind: ir.KindEnum, EnumValues: []string{"a.created"}},
		{Name: "SubscribedEvent", Kind: ir.KindUnion, Variants: []*ir.Schema{
			{Kind: ir.KindRef, Ref: "EventType"},
			{Kind: ir.KindConst, Const: "*"},
		}},
	}}
	out := renderModels(api)
	if !strings.Contains(out, "type SubscribedEvent = EventType") {
		t.Errorf("string union should alias EventType\n%s", out)
	}
}

// TestRenderWritesGofmtFiles is the end-to-end check: a tiny API renders all files,
// the Go sources are valid gofmt output, and the lock records provenance.
func TestRenderWritesGofmtFiles(t *testing.T) {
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
			{Name: "created_at", Schema: &ir.Schema{Kind: ir.KindDateTime}, Required: true},
		}}},
	}
	dir := t.TempDir()
	if err := Render(api, GenInfo{GeneratorVersion: "test", SpecSHA: "abc123"}, dir); err != nil {
		t.Fatalf("Render: %v", err)
	}
	models, err := os.ReadFile(filepath.Join(dir, "zz_generated_models.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"// Code generated by sdkgen. DO NOT EDIT.",
		"package shadway",
		"type Widget struct {",
		"CreatedAt time.Time `json:\"created_at\"`",
	} {
		if !strings.Contains(string(models), want) {
			t.Errorf("models missing %q", want)
		}
	}
	ops, err := os.ReadFile(filepath.Join(dir, "zz_generated_operations.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"const APIVersion = \"2026-08-12\"",
		"GetWidget: OperationSpec{",
		`"/v1/widgets/{widget_id}"`,
		`[]string{"widget_id"}`,
	} {
		if !strings.Contains(string(ops), want) {
			t.Errorf("operations missing %q", want)
		}
	}
	lock, err := os.ReadFile(filepath.Join(dir, "sdkgen.lock"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"specSHA256": "abc123"`, `"target": "go"`, `"apiVersion": "2026-08-12"`} {
		if !strings.Contains(string(lock), want) {
			t.Errorf("lock missing %q", want)
		}
	}
}
