package openapi_test

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

//go:embed openapi.yaml
var contract []byte

// TestContract protects product decisions that a generic OpenAPI linter cannot:
// the contract is authoritative, mutations are replay-safe, mandate lifecycle
// changes are commands, and implementation mechanisms never become public nouns.
func TestContract(t *testing.T) {
	t.Parallel()

	var syntax yaml.Node
	if err := yaml.Unmarshal(contract, &syntax); err != nil {
		t.Fatalf("parse OpenAPI YAML: %v", err)
	}
	checkDuplicateKeys(t, &syntax, "$")

	var doc map[string]any
	if err := yaml.Unmarshal(contract, &doc); err != nil {
		t.Fatalf("decode OpenAPI document: %v", err)
	}
	if got := stringValue(t, doc, "openapi"); got != "3.1.2" {
		t.Fatalf("openapi = %q, want 3.1.2", got)
	}

	assertRefsResolve(t, doc, doc, "$")
	assertPublicVocabulary(t)
	assertSDKGenerationPolicy(t, doc)
	assertShadwaySDKMetadata(t, doc)
	assertOperations(t, doc)
	assertMandateCommands(t, doc)
	assertEventDiscriminator(t, doc)
	assertThreadEventUnion(t, doc)
	assertWorkspaceEvents(t, doc)
	assertResourceReachability(t, doc)
	assertRetrieveForDelete(t, doc)
}

// pathSegments splits a path into its non-empty segments.
func pathSegments(path string) []string {
	var out []string
	for _, s := range strings.Split(path, "/") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func isPathParam(segment string) bool {
	return strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}")
}

// assertResourceReachability enforces that every id you can retrieve you can also
// discover: some collection lists the resource, or the retrieve is annotated with
// a deliberate out-of-band discovery path. A get-by-id whose id appears in no
// listing is dead weight — a client can call it only with an id it has no
// documented way to obtain. Information needs shipped in exactly this state.
func assertResourceReachability(t *testing.T, doc map[string]any) {
	t.Helper()
	paths := objectValue(t, doc, "paths")

	// A "listed noun" is the trailing literal segment of any GET path — the name
	// of a collection a client can enumerate, whether top-level (/v1/agents) or
	// under a parent (/v1/mandates/{id}/issues).
	listed := map[string]bool{}
	for path, raw := range paths {
		if strings.HasPrefix(path, "x-") {
			continue
		}
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, hasGet := item["get"]; !hasGet {
			continue
		}
		segs := pathSegments(path)
		if last := segs[len(segs)-1]; !isPathParam(last) {
			listed[last] = true
		}
	}

	for path, raw := range paths {
		if strings.HasPrefix(path, "x-") {
			continue
		}
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		get, ok := item["get"].(map[string]any)
		if !ok {
			continue
		}
		segs := pathSegments(path)
		if len(segs) < 2 || !isPathParam(segs[len(segs)-1]) {
			continue // not a retrieve-by-id
		}
		noun := segs[len(segs)-2]
		if listed[noun] {
			continue
		}
		if _, deliberate := get["x-shadway-discovery"]; deliberate {
			continue
		}
		t.Errorf("GET %s retrieves by id, but no collection lists %q and it has no x-shadway-discovery annotation: the id is undiscoverable", path, noun)
	}
}

// assertRetrieveForDelete enforces that a resource you can DELETE by id you can
// also GET by id, unless the delete is annotated as a deliberate exception. A
// delete without a matching retrieve is an asymmetry that surprises SDK users and
// signals a resource that was expanded without keeping its CRUD surface whole.
func assertRetrieveForDelete(t *testing.T, doc map[string]any) {
	t.Helper()
	paths := objectValue(t, doc, "paths")
	for path, raw := range paths {
		if strings.HasPrefix(path, "x-") {
			continue
		}
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		del, ok := item["delete"].(map[string]any)
		if !ok {
			continue
		}
		segs := pathSegments(path)
		if !isPathParam(segs[len(segs)-1]) {
			continue // a delete on a sub-action, not a resource by id
		}
		if _, hasGet := item["get"]; hasGet {
			continue
		}
		if _, deliberate := del["x-shadway-no-retrieve"]; deliberate {
			continue
		}
		t.Errorf("DELETE %s removes a resource by id, but there is no GET on the same path and no x-shadway-no-retrieve annotation", path)
	}
}

func checkDuplicateKeys(t *testing.T, n *yaml.Node, path string) {
	t.Helper()
	if n.Kind == yaml.MappingNode {
		seen := make(map[string]struct{}, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i].Value
			if _, ok := seen[key]; ok {
				t.Errorf("%s has duplicate YAML key %q", path, key)
			}
			seen[key] = struct{}{}
			checkDuplicateKeys(t, n.Content[i+1], path+"."+key)
		}
		return
	}
	for i, child := range n.Content {
		checkDuplicateKeys(t, child, fmt.Sprintf("%s[%d]", path, i))
	}
}

func assertRefsResolve(t *testing.T, root map[string]any, value any, path string) {
	t.Helper()
	switch value := value.(type) {
	case map[string]any:
		if ref, ok := value["$ref"].(string); ok {
			if !strings.HasPrefix(ref, "#/") {
				t.Errorf("%s uses external ref %q; keep the canonical contract self-contained", path, ref)
			} else if _, ok := resolvePointer(root, strings.TrimPrefix(ref, "#/")); !ok {
				t.Errorf("%s has unresolved ref %q", path, ref)
			}
		}
		for key, child := range value {
			assertRefsResolve(t, root, child, path+"."+key)
		}
	case []any:
		for i, child := range value {
			assertRefsResolve(t, root, child, fmt.Sprintf("%s[%d]", path, i))
		}
	}
}

func resolvePointer(root map[string]any, pointer string) (any, bool) {
	var current any = root
	for _, token := range strings.Split(pointer, "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[token]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func assertPublicVocabulary(t *testing.T) {
	t.Helper()
	lower := strings.ToLower(string(contract))
	for _, mechanism := range []string{
		"dbos", "checkpoint", "executor lease", "verification job", "model invocation",
		"task_id", "run_id", "/v1/runs",
		// The classifier's vendor stays behind the judge port.
		"jev", "typesafe",
	} {
		if strings.Contains(lower, mechanism) {
			t.Errorf("public contract leaks implementation mechanism %q", mechanism)
		}
	}
}

func assertOperations(t *testing.T, doc map[string]any) {
	t.Helper()
	paths := objectValue(t, doc, "paths")
	seenIDs := make(map[string]string)
	methods := []string{"get", "post", "patch", "put", "delete"}
	for path, rawItem := range paths {
		if strings.HasPrefix(path, "x-") {
			continue
		}
		if !strings.HasPrefix(path, "/v1/") {
			t.Errorf("path %q is not explicitly versioned", path)
		}
		item, ok := rawItem.(map[string]any)
		if !ok {
			t.Errorf("path %q is not an object", path)
			continue
		}
		for _, method := range methods {
			rawOp, ok := item[method]
			if !ok {
				continue
			}
			op, ok := rawOp.(map[string]any)
			if !ok {
				t.Errorf("%s %s is not an object", strings.ToUpper(method), path)
				continue
			}
			where := strings.ToUpper(method) + " " + path
			operationID := stringValue(t, op, "operationId")
			if previous, duplicate := seenIDs[operationID]; duplicate {
				t.Errorf("operationId %q is shared by %s and %s", operationID, previous, where)
			}
			seenIDs[operationID] = where
			for _, field := range []string{"summary", "description", "tags", "responses"} {
				if _, exists := op[field]; !exists {
					t.Errorf("%s has no %s", where, field)
				}
			}
			responses, ok := op["responses"].(map[string]any)
			if !ok || responses["default"] == nil {
				t.Errorf("%s has no default structured error response", where)
			}
			if method != "get" && !hasParameterRef(op, "#/components/parameters/IdempotencyKey") && !hasParameterRef(op, "#/components/parameters/RequiredIdempotencyKey") {
				t.Errorf("%s has no Idempotency-Key parameter", where)
			}
			if strings.HasPrefix(operationID, "list") {
				assertCursorPagination(t, op, where)
			}
		}
	}
}

func assertSDKGenerationPolicy(t *testing.T, doc map[string]any) {
	t.Helper()

	security, ok := doc["security"].([]any)
	if !ok || len(security) != 1 {
		t.Fatal("global security must contain one apiKey requirement")
	}
	requirement, ok := security[0].(map[string]any)
	if !ok || requirement["apiKey"] == nil {
		t.Error("global security must use the SDK-facing apiKey name")
	}

	components := objectValue(t, doc, "components")
	schemes := objectValue(t, components, "securitySchemes")
	if schemes["apiKey"] == nil {
		t.Error("components.securitySchemes must define apiKey")
	}
	if schemes["bearerAuth"] != nil {
		t.Error("components.securitySchemes must not expose bearerAuth as the SDK credential name")
	}

	paths := objectValue(t, doc, "paths")
	streamPath := objectValue(t, paths, "/v1/mandates/{mandate_id}/events/stream")
	stream := objectValue(t, streamPath, "get")
	responses := objectValue(t, stream, "responses")
	okResponse := objectValue(t, responses, "200")
	content := objectValue(t, okResponse, "content")
	eventStream := objectValue(t, content, "text/event-stream")
	schema := objectValue(t, eventStream, "schema")
	if schema["$ref"] != "#/components/schemas/MandateEventStreamMessage" {
		t.Error("mandate event stream must use the SSE message envelope")
	}

	schemas := objectValue(t, components, "schemas")
	message := objectValue(t, schemas, "MandateEventStreamMessage")
	properties := objectValue(t, message, "properties")
	if len(properties) != 2 {
		t.Errorf("SSE message has %d fields, want only id and data", len(properties))
	}
	id := objectValue(t, properties, "id")
	data := objectValue(t, properties, "data")
	if id["$ref"] != "#/components/schemas/EventID" {
		t.Error("SSE message id must be an EventID")
	}
	if data["$ref"] != "#/components/schemas/Event" {
		t.Error("SSE message data must be a typed Event")
	}
}

// assertShadwaySDKMetadata guards the one piece of SDK shape the contract cannot
// derive on its own: every SDK-visible operation carries an x-shadway-sdk
// resource/method mapping that names its client group and method. Everything else
// the generator needs — idempotency, pagination, SSE, errors — is derived from the
// universal contract rules the other checks already enforce, so this deliberately
// asserts only that the ergonomic mapping is present and well formed.
func assertShadwaySDKMetadata(t *testing.T, doc map[string]any) {
	t.Helper()
	paths := objectValue(t, doc, "paths")
	methods := []string{"get", "post", "patch", "put", "delete"}
	for path, rawItem := range paths {
		if strings.HasPrefix(path, "x-") {
			continue
		}
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		for _, method := range methods {
			op, ok := item[method].(map[string]any)
			if !ok {
				continue
			}
			where := strings.ToUpper(method) + " " + path
			sdk, ok := op["x-shadway-sdk"].(map[string]any)
			if !ok {
				t.Errorf("%s has no x-shadway-sdk resource/method mapping", where)
				continue
			}
			if stringValue(t, sdk, "resource") == "" {
				t.Errorf("%s x-shadway-sdk.resource is empty", where)
			}
			if stringValue(t, sdk, "method") == "" {
				t.Errorf("%s x-shadway-sdk.method is empty", where)
			}
		}
	}
}

// assertCursorPagination proves a list operation is paginated the one way the
// contract paginates everywhere: an `after` cursor parameter. The generator
// derives pagination from exactly this signal (the After parameter plus the
// universal $.next_cursor envelope), so the contract needs no vendor pagination
// extension to describe it.
func assertCursorPagination(t *testing.T, operation map[string]any, where string) {
	t.Helper()
	if !hasParameterRef(operation, "#/components/parameters/After") {
		t.Errorf("%s is a list operation but does not accept the After cursor parameter", where)
	}
}

func hasParameterRef(operation map[string]any, want string) bool {
	params, _ := operation["parameters"].([]any)
	for _, raw := range params {
		param, _ := raw.(map[string]any)
		if param["$ref"] == want {
			return true
		}
	}
	return false
}

func assertMandateCommands(t *testing.T, doc map[string]any) {
	t.Helper()
	paths := objectValue(t, doc, "paths")
	for _, command := range []string{"pause", "resume", "cancel"} {
		path := "/v1/mandates/{mandate_id}/" + command
		item, ok := paths[path].(map[string]any)
		if !ok || item["post"] == nil {
			t.Errorf("mandate command %q must be an explicit POST", command)
		}
	}
	mandate, _ := paths["/v1/mandates/{mandate_id}"].(map[string]any)
	if mandate["patch"] != nil || mandate["put"] != nil {
		t.Error("mandate lifecycle or authority must not be directly mutable")
	}
	if paths["/v1/mandates/{mandate_id}/amendments"] == nil {
		t.Error("authority changes must be represented as immutable amendments")
	}
}

func assertEventDiscriminator(t *testing.T, doc map[string]any) {
	t.Helper()
	schemas := objectValue(t, objectValue(t, doc, "components"), "schemas")
	event := objectValue(t, schemas, "Event")
	discriminator := objectValue(t, event, "discriminator")
	if got := stringValue(t, discriminator, "propertyName"); got != "type" {
		t.Errorf("Event discriminator = %q, want type", got)
	}
	mapping := objectValue(t, discriminator, "mapping")
	eventType := objectValue(t, schemas, "EventType")
	rawEnum, ok := eventType["enum"].([]any)
	if !ok {
		t.Fatal("EventType.enum is not an array")
	}
	types := make([]string, 0, len(rawEnum))
	for _, raw := range rawEnum {
		value, ok := raw.(string)
		if !ok {
			t.Fatalf("EventType contains non-string value %v", raw)
		}
		types = append(types, value)
	}
	slices.Sort(types)
	keys := make([]string, 0, len(mapping))
	for key := range mapping {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if !slices.Equal(types, keys) {
		t.Errorf("EventType values %v do not match discriminator mappings %v", types, keys)
	}
}

// assertThreadEventUnion keeps the thread stream's union whole: every member
// of ThreadEvent's oneOf has a discriminator mapping and every mapping names
// a member.
func assertThreadEventUnion(t *testing.T, doc map[string]any) {
	t.Helper()
	schemas := objectValue(t, objectValue(t, doc, "components"), "schemas")
	event := objectValue(t, schemas, "ThreadEvent")
	mapping := objectValue(t, objectValue(t, event, "discriminator"), "mapping")
	rawOneOf, ok := event["oneOf"].([]any)
	if !ok {
		t.Fatal("ThreadEvent.oneOf is not an array")
	}
	members := make([]string, 0, len(rawOneOf))
	for _, raw := range rawOneOf {
		member, _ := raw.(map[string]any)
		ref, _ := member["$ref"].(string)
		members = append(members, ref)
	}
	mapped := make([]string, 0, len(mapping))
	for _, raw := range mapping {
		ref, _ := raw.(string)
		mapped = append(mapped, ref)
	}
	slices.Sort(members)
	slices.Sort(mapped)
	if !slices.Equal(members, mapped) {
		t.Errorf("ThreadEvent members %v do not match its discriminator mappings %v", members, mapped)
	}
	for _, typ := range []string{
		"thread", "text", "status", "reset", "message", "done", "error",
	} {
		ref, ok := mapping[typ].(string)
		if !ok {
			t.Errorf("ThreadEvent has no %q event", typ)
			continue
		}
		member, ok := resolvePointer(doc, strings.TrimPrefix(ref, "#/"))
		if !ok {
			continue
		}
		allOf, _ := member.(map[string]any)["allOf"].([]any)
		if len(allOf) != 1 {
			t.Errorf("%s must be one {type, data} object", ref)
			continue
		}
		body, _ := allOf[0].(map[string]any)
		props, _ := body["properties"].(map[string]any)
		typeSchema, _ := props["type"].(map[string]any)
		if typeSchema["const"] != typ {
			t.Errorf("%s type const = %v, want %q", ref, typeSchema["const"], typ)
		}
	}
}

func objectValue(t *testing.T, object map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := object[key].(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object", key)
	}
	return value
}

func stringValue(t *testing.T, object map[string]any, key string) string {
	t.Helper()
	value, ok := object[key].(string)
	if !ok || value == "" {
		t.Fatalf("%s is not a non-empty string", key)
	}
	return value
}

// assertWorkspaceEvents holds workspace events to the same rules as mandate
// events: a discriminated union whose mapping names exactly the enumerated
// types, every variant built on the shared base, and a stream whose frames
// carry the typed event. Workspace events are a separate noun from mandate
// events because they have no mandate (events.mandate is required), so they
// must never leak into the mandate Event union either.
func assertWorkspaceEvents(t *testing.T, doc map[string]any) {
	t.Helper()
	schemas := objectValue(t, objectValue(t, doc, "components"), "schemas")
	event := objectValue(t, schemas, "WorkspaceEvent")
	discriminator := objectValue(t, event, "discriminator")
	if got := stringValue(t, discriminator, "propertyName"); got != "type" {
		t.Errorf("WorkspaceEvent discriminator = %q, want type", got)
	}
	mapping := objectValue(t, discriminator, "mapping")
	rawEnum, ok := objectValue(t, schemas, "WorkspaceEventType")["enum"].([]any)
	if !ok {
		t.Fatal("WorkspaceEventType.enum is not an array")
	}
	types := make([]string, 0, len(rawEnum))
	for _, raw := range rawEnum {
		value, ok := raw.(string)
		if !ok {
			t.Fatalf("WorkspaceEventType contains non-string value %v", raw)
		}
		types = append(types, value)
	}
	slices.Sort(types)
	keys := make([]string, 0, len(mapping))
	for key, rawRef := range mapping {
		keys = append(keys, key)
		ref, _ := rawRef.(string)
		variant, ok := resolvePointer(doc, strings.TrimPrefix(ref, "#/"))
		if !ok {
			t.Errorf("workspace event %q maps to unresolved %q", key, ref)
			continue
		}
		allOf, _ := variant.(map[string]any)["allOf"].([]any)
		if len(allOf) == 0 || allOf[0].(map[string]any)["$ref"] != "#/components/schemas/WorkspaceEventBase" {
			t.Errorf("workspace event %q variant does not extend WorkspaceEventBase", key)
		}
	}
	slices.Sort(keys)
	if !slices.Equal(types, keys) {
		t.Errorf("WorkspaceEventType values %v do not match discriminator mappings %v", types, keys)
	}

	mandateMapping := objectValue(t, objectValue(t, objectValue(t, schemas, "Event"), "discriminator"), "mapping")
	for _, key := range keys {
		if _, clash := mandateMapping[key]; clash {
			t.Errorf("workspace event type %q is also a mandate event type", key)
		}
	}

	paths := objectValue(t, doc, "paths")
	stream := objectValue(t, objectValue(t, paths, "/v1/workspace_events/stream"), "get")
	schema := objectValue(t, objectValue(t, objectValue(t, objectValue(t, objectValue(t, stream, "responses"), "200"), "content"), "text/event-stream"), "schema")
	if schema["$ref"] != "#/components/schemas/WorkspaceEventStreamMessage" {
		t.Error("workspace event stream must use the workspace SSE message envelope")
	}
}
