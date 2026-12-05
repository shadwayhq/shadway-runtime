package shadway

import (
	"math"
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

func f64(v float64) *float64 { return &v }

// testVocabulary is one vocabulary exercising every constraint kind.
func testVocabulary(t *testing.T) Vocabulary {
	t.Helper()
	v, err := NewVocabulary(
		ActionSpec{
			Name:        "email.send",
			Description: "Send a new email.",
			Params: []ParamSpec{
				{Key: "to", Type: ParamStringList, Required: true, MaxLen: 3},
				{Key: "subject", Type: ParamString, Required: true, MaxLen: 16},
				{Key: "body", Type: ParamString, Required: true},
				{Key: "priority", Type: ParamString, Enum: []string{"low", "normal", "high"}},
				{Key: "retries", Type: ParamInteger, Min: f64(0), Max: f64(5)},
				{Key: "weight", Type: ParamNumber, Min: f64(0.5)},
				{Key: "html", Type: ParamBoolean},
				{Key: "headers", Type: ParamObject},
			},
			Output: []ParamSpec{
				{Key: "message_id", Type: ParamString},
			},
		},
		ActionSpec{
			Name:        "email.read_thread",
			Description: "Read a thread.",
			Params:      []ParamSpec{{Key: "thread_id", Type: ParamString, Required: true}},
			Idempotent:  true,
		},
	)
	if err != nil {
		t.Fatalf("NewVocabulary: %v", err)
	}
	return v
}

// validSend is a fully conforming email.send proposal.
func validSend() Action {
	return Action{Name: "email.send", Params: map[string]any{
		"to":      []string{"a@example.com"},
		"subject": "quote",
		"body":    "hello",
	}}
}

func TestNewVocabularyRejectsMalformedSpecs(t *testing.T) {
	cases := []struct {
		name  string
		specs []ActionSpec
	}{
		{"empty", nil},
		{"no namespace", []ActionSpec{{Name: "send"}}},
		{"empty verb", []ActionSpec{{Name: "email."}}},
		{"two dots", []ActionSpec{{Name: "email.send.now"}}},
		{"uppercase segment", []ActionSpec{{Name: "email.Send"}}},
		{"mixed capabilities", []ActionSpec{{Name: "email.send"}, {Name: "phone.call"}}},
		{"duplicate action", []ActionSpec{{Name: "email.send"}, {Name: "email.send"}}},
		{"param key not snake_case", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "threadID", Type: ParamString}}}}},
		{"duplicate param key", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "to", Type: ParamString}, {Key: "to", Type: ParamString}}}}},
		{"unknown param type", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "to", Type: "uuid"}}}}},
		{"enum on non-string", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "n", Type: ParamInteger, Enum: []string{"1"}}}}}},
		{"min on non-numeric", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "to", Type: ParamString, Min: f64(1)}}}}},
		{"min exceeds max", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "n", Type: ParamInteger, Min: f64(9), Max: f64(1)}}}}},
		{"negative max_len", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "to", Type: ParamString, MaxLen: -1}}}}},
		{"max_len on boolean", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "b", Type: ParamBoolean, MaxLen: 4}}}}},
		{"malformed output spec", []ActionSpec{{Name: "email.send",
			Output: []ParamSpec{{Key: "MessageID", Type: ParamString}}}}},
		{"unknown role", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "to", Type: ParamString, Role: "audience"}}}}},
		{"recipient on number", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "to", Type: ParamInteger, Role: RoleRecipient}}}}},
		{"amount on string", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "amount", Type: ParamString, Role: RoleAmount}}}}},
		{"protected param not sensitive", []ActionSpec{{Name: "email.send",
			Params: []ParamSpec{{Key: "ssn", Type: ParamString, Role: RoleFreeText,
				Protected: &protecteddata.ProtectedParam{Kind: protecteddata.KindSSN, Projection: protecteddata.ProjectionFull}}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewVocabulary(tc.specs...); err == nil {
				t.Fatalf("NewVocabulary accepted malformed specs")
			}
		})
	}
}

func TestValidateProducesEachViolation(t *testing.T) {
	v := testVocabulary(t)

	mutate := func(mutation func(a *Action)) Action {
		a := validSend()
		mutation(&a)
		return a
	}

	cases := []struct {
		name   string
		action Action
		want   []Violation
	}{
		{
			name:   "unknown action",
			action: Action{Name: "email.forward"},
			want:   []Violation{{Code: ViolationUnknownAction}},
		},
		{
			name:   "unnamespaced action",
			action: Action{Name: "send"},
			want:   []Violation{{Code: ViolationUnknownAction}},
		},
		{
			name:   "missing required",
			action: mutate(func(a *Action) { delete(a.Params, "subject") }),
			want:   []Violation{{Code: ViolationMissingParam, Key: "subject"}},
		},
		{
			name:   "unexpected param",
			action: mutate(func(a *Action) { a.Params["attachment"] = "x" }),
			want:   []Violation{{Code: ViolationUnexpectedParam, Key: "attachment"}},
		},
		{
			name:   "wrong type string",
			action: mutate(func(a *Action) { a.Params["subject"] = 7 }),
			want:   []Violation{{Code: ViolationInvalidType, Key: "subject"}},
		},
		{
			name:   "wrong type list",
			action: mutate(func(a *Action) { a.Params["to"] = "a@example.com" }),
			want:   []Violation{{Code: ViolationInvalidType, Key: "to"}},
		},
		{
			name:   "list with non-string item",
			action: mutate(func(a *Action) { a.Params["to"] = []any{"a@example.com", 4} }),
			want:   []Violation{{Code: ViolationInvalidType, Key: "to"}},
		},
		{
			name:   "wrong type boolean",
			action: mutate(func(a *Action) { a.Params["html"] = "yes" }),
			want:   []Violation{{Code: ViolationInvalidType, Key: "html"}},
		},
		{
			name:   "wrong type object",
			action: mutate(func(a *Action) { a.Params["headers"] = []any{"k"} }),
			want:   []Violation{{Code: ViolationInvalidType, Key: "headers"}},
		},
		{
			name:   "fractional integer",
			action: mutate(func(a *Action) { a.Params["retries"] = 1.5 }),
			want:   []Violation{{Code: ViolationInvalidType, Key: "retries"}},
		},
		{
			name:   "enum miss",
			action: mutate(func(a *Action) { a.Params["priority"] = "urgent" }),
			want:   []Violation{{Code: ViolationInvalidValue, Key: "priority"}},
		},
		{
			name:   "integer over max",
			action: mutate(func(a *Action) { a.Params["retries"] = float64(6) }),
			want:   []Violation{{Code: ViolationOutOfRange, Key: "retries"}},
		},
		{
			name:   "number under min",
			action: mutate(func(a *Action) { a.Params["weight"] = 0.25 }),
			want:   []Violation{{Code: ViolationOutOfRange, Key: "weight"}},
		},
		{
			name:   "non-finite number",
			action: mutate(func(a *Action) { a.Params["weight"] = math.NaN() }),
			want:   []Violation{{Code: ViolationInvalidType, Key: "weight"}},
		},
		{
			name:   "string over max_len",
			action: mutate(func(a *Action) { a.Params["subject"] = "this subject is far too long" }),
			want:   []Violation{{Code: ViolationOutOfRange, Key: "subject"}},
		},
		{
			name: "list over max_len",
			action: mutate(func(a *Action) {
				a.Params["to"] = []string{"a@x.com", "b@x.com", "c@x.com", "d@x.com"}
			}),
			want: []Violation{{Code: ViolationOutOfRange, Key: "to"}},
		},
		{
			name:   "nil params on required specs",
			action: Action{Name: "email.read_thread"},
			want:   []Violation{{Code: ViolationMissingParam, Key: "thread_id"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := v.Validate(tc.action)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Validate = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestObjectListValidation(t *testing.T) {
	v, err := NewVocabulary(ActionSpec{
		Name:   "email.read",
		Params: []ParamSpec{{Key: "messages", Type: ParamObjectList, Required: true, MaxLen: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		val  any
		want ViolationCode
	}{
		{"json decoded", []any{map[string]any{"id": "1"}}, ""},
		{"go built", []map[string]any{{"id": "1"}}, ""},
		{"non object item", []any{map[string]any{"id": "1"}, "bad"}, ViolationInvalidType},
		{"not a list", map[string]any{"id": "1"}, ViolationInvalidType},
		{"too many", []any{map[string]any{}, map[string]any{}, map[string]any{}}, ViolationOutOfRange},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := v.Validate(Action{Name: "email.read", Params: map[string]any{"messages": tc.val}})
			if tc.want == "" && got != nil {
				t.Fatalf("Validate = %+v, want nil", got)
			}
			if tc.want != "" && (len(got) != 1 || got[0].Code != tc.want) {
				t.Fatalf("Validate = %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestVocabularyIsDeeplyImmutable(t *testing.T) {
	minVal, maxVal := 1.0, 5.0
	specs := []ActionSpec{{
		Name: "toy.run",
		Params: []ParamSpec{{
			Key: "mode", Type: ParamString, Required: true, Enum: []string{"safe"},
		}, {
			Key: "count", Type: ParamNumber, Min: &minVal, Max: &maxVal,
		}},
	}}
	v, err := NewVocabulary(specs...)
	if err != nil {
		t.Fatal(err)
	}

	// Mutating construction inputs must not rewrite an accepted contract.
	specs[0].Params[0].Required = false
	specs[0].Params[0].Enum[0] = "unsafe"
	*specs[0].Params[1].Min = -100
	*specs[0].Params[1].Max = 100

	// Mutating accessor results must not reach the internal representation.
	got, ok := v.Spec("toy.run")
	if !ok {
		t.Fatal("missing spec")
	}
	got.Params[0].Required = false
	got.Params[0].Enum[0] = "unsafe"
	*got.Params[1].Min = -100
	all := v.Specs()
	all[0].Params[1].Max = f64(100)

	want := []Violation{
		{Code: ViolationMissingParam, Key: "mode"},
		{Code: ViolationOutOfRange, Key: "count"},
	}
	action := Action{Name: "toy.run", Params: map[string]any{"count": float64(10)}}
	if violations := v.Validate(action); !reflect.DeepEqual(violations, want) {
		t.Fatalf("vocabulary changed through an alias: got %+v, want %+v", violations, want)
	}
}

func TestValidateConformingAction(t *testing.T) {
	v := testVocabulary(t)

	full := validSend()
	full.Params["priority"] = "high"
	full.Params["retries"] = float64(3) // JSON decoding delivers numbers as float64
	full.Params["weight"] = 1.5
	full.Params["html"] = true
	full.Params["headers"] = map[string]any{"x": "y"}
	full.Params["to"] = []any{"a@example.com", "b@example.com"} // JSON-decoded list shape

	if got := v.Validate(full); got != nil {
		t.Fatalf("Validate(conforming) = %+v, want nil", got)
	}
	// Go-integer params (hand-built, not JSON-decoded) satisfy numeric specs.
	full.Params["retries"] = 2
	if got := v.Validate(full); got != nil {
		t.Fatalf("Validate(int param) = %+v, want nil", got)
	}
}

func TestValidateReportsAllViolationsDeterministically(t *testing.T) {
	v := testVocabulary(t)
	a := Action{Name: "email.send", Params: map[string]any{
		// missing to/subject/body entirely; two junk keys to prove sorted order.
		"zzz": 1,
		"aaa": 2,
	}}
	want := []Violation{
		{Code: ViolationMissingParam, Key: "to"},
		{Code: ViolationMissingParam, Key: "subject"},
		{Code: ViolationMissingParam, Key: "body"},
		{Code: ViolationUnexpectedParam, Key: "aaa"},
		{Code: ViolationUnexpectedParam, Key: "zzz"},
	}
	for range 50 { // map iteration must never leak into the report's order
		if got := v.Validate(a); !reflect.DeepEqual(got, want) {
			t.Fatalf("Validate = %+v, want %+v", got, want)
		}
	}
}

func TestZeroVocabularyRejectsEverything(t *testing.T) {
	var v Vocabulary
	if got := v.Validate(validSend()); !reflect.DeepEqual(got, []Violation{{Code: ViolationUnknownAction}}) {
		t.Fatalf("zero Vocabulary.Validate = %+v, want unknown_action", got)
	}
	if v.Capability() != "" || v.Len() != 0 || v.Specs() != nil {
		t.Fatalf("zero Vocabulary is not empty: %q %d %v", v.Capability(), v.Len(), v.Specs())
	}
}

func TestSpecsStableOrder(t *testing.T) {
	v, err := NewVocabulary(
		ActionSpec{Name: "email.send"},
		ActionSpec{Name: "email.reply"},
		ActionSpec{Name: "email.read_thread"},
	)
	if err != nil {
		t.Fatalf("NewVocabulary: %v", err)
	}
	want := []string{"email.read_thread", "email.reply", "email.send"}
	for range 20 {
		specs := v.Specs()
		for i, s := range specs {
			if s.Name != want[i] {
				t.Fatalf("Specs()[%d] = %q, want %q", i, s.Name, want[i])
			}
		}
	}
	if v.Capability() != "email" {
		t.Fatalf("Capability = %q, want email", v.Capability())
	}
	if _, ok := v.Spec("email.reply"); !ok {
		t.Fatalf("Spec(email.reply) not found")
	}
}

func TestMustVocabularyPanicsOnMalformedSpec(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatalf("MustVocabulary did not panic")
		}
	}()
	MustVocabulary(ActionSpec{Name: "not-namespaced"})
}

// TestParamRolesAccepted proves every member of the closed role set is accepted
// on a type it fits, and that roles survive the vocabulary's defensive copy.
func TestParamRolesAccepted(t *testing.T) {
	cases := []struct {
		role ParamRole
		typ  ParamType
	}{
		{RoleRecipient, ParamString}, {RoleRecipient, ParamStringList},
		{RoleAmount, ParamInteger}, {RoleAmount, ParamNumber},
		{RoleCurrency, ParamString}, {RoleRecord, ParamString},
		{RoleFreeText, ParamString}, {RoleSensitive, ParamObject}, {RoleNone, ParamBoolean},
	}
	for _, tc := range cases {
		t.Run(string(tc.role)+"/"+string(tc.typ), func(t *testing.T) {
			v, err := NewVocabulary(ActionSpec{Name: "x.do", Params: []ParamSpec{{Key: "p", Type: tc.typ, Role: tc.role}}})
			if err != nil {
				t.Fatalf("NewVocabulary: %v", err)
			}
			spec, _ := v.Spec("x.do")
			if spec.Params[0].Role != tc.role {
				t.Fatalf("role = %q, want %q", spec.Params[0].Role, tc.role)
			}
		})
	}
}
