package recipe

import (
	"errors"
	"strings"
	"testing"
)

// mapEnv is a test environment: types and values keyed by dotted path.
type mapEnv struct {
	types  map[string]FieldType
	values map[string]any
}

func (e mapEnv) LookupType(path []string) (FieldType, bool) {
	t, ok := e.types[strings.Join(path, ".")]
	return t, ok
}

func (e mapEnv) LookupValue(path []string) any { return e.values[strings.Join(path, ".")] }

func testEnv() mapEnv {
	return mapEnv{
		types: map[string]FieldType{
			"po.amount": TypeNumber, "po.vendor": TypeText, "po.urgent": TypeBoolean,
			"po.lines": TypeList, "po.due": TypeDate, "po.raw": TypeAny, "po.meta": TypeRecord,
			"po.missing": TypeText,
		},
		values: map[string]any{
			"po.amount": 1250.5, "po.vendor": "Acme Corp", "po.urgent": true,
			"po.lines": []any{10.0, 20.0, 12.5}, "po.due": "2026-10-01T00:00:00Z",
			"po.raw": "x", "po.meta": map[string]any{"k": "v"},
		},
	}
}

func TestParseAndEval(t *testing.T) {
	env := testEnv()
	cases := []struct {
		name     string
		src      string
		wantType FieldType
		want     any
	}{
		{"number literal", "42", TypeNumber, 42.0},
		{"leading equals", "= 1 + 2", TypeNumber, 3.0},
		{"precedence", "2 + 3 * 4", TypeNumber, 14.0},
		{"parentheses", "(2 + 3) * 4", TypeNumber, 20.0},
		{"unary minus", "-po.amount", TypeNumber, -1250.5},
		{"modulo", "10 % 4", TypeNumber, 2.0},
		{"division", "po.amount / 2", TypeNumber, 625.25},
		{"concat number renders plainly", `"Order " & 12`, TypeText, "Order 12"},
		{"concat field", `po.vendor & " / " & po.amount`, TypeText, "Acme Corp / 1250.5"},
		{"single quotes", `'single'`, TypeText, "single"},
		{"escaped quote", `"say \"hi\""`, TypeText, `say "hi"`},
		{"equals text case-insensitive", `po.vendor = "acme corp"`, TypeBoolean, true},
		{"double equals", `po.amount == 1250.5`, TypeBoolean, true},
		{"not equals", `po.amount <> 1`, TypeBoolean, true},
		{"bang equals", `po.amount != 1250.5`, TypeBoolean, false},
		{"less", "po.amount < 2000", TypeBoolean, true},
		{"greater equal", "po.amount >= 1250.5", TypeBoolean, true},
		{"text ordering", `"b" > "A"`, TypeBoolean, true},
		{"date compared to text", `po.due > "2026-01-01"`, TypeBoolean, true},
		{"and", "po.urgent and po.amount > 1000", TypeBoolean, true},
		{"or short-circuits", "po.urgent or 1/0 > 1", TypeBoolean, true},
		{"and short-circuits", "not po.urgent and 1/0 > 1", TypeBoolean, false},
		{"not", "not po.urgent", TypeBoolean, false},
		{"keywords are case-insensitive", "TRUE AND NOT false", TypeBoolean, true},
		{"null equals null", "null = null", TypeBoolean, true},
		{"missing ref is null", "po.missing = null", TypeBoolean, true},
		{"arithmetic on null is null", "po.missing_num + 1", TypeNumber, nil},
		{"upper", "upper(po.vendor)", TypeText, "ACME CORP"},
		{"lower", "lower(po.vendor)", TypeText, "acme corp"},
		{"trim", `trim("  x  ")`, TypeText, "x"},
		{"len text", "len(po.vendor)", TypeNumber, 9.0},
		{"len list", "len(po.lines)", TypeNumber, 3.0},
		{"len null", "len(po.missing)", TypeNumber, 0.0},
		{"left", "left(po.vendor, 4)", TypeText, "Acme"},
		{"right clamps", "right(po.vendor, 99)", TypeText, "Acme Corp"},
		{"contains", `contains(po.vendor, "CORP")`, TypeBoolean, true},
		{"starts_with", `starts_with(po.vendor, "ac")`, TypeBoolean, true},
		{"ends_with", `ends_with(po.vendor, "x")`, TypeBoolean, false},
		{"replace", `replace(po.vendor, "Corp", "Inc")`, TypeText, "Acme Inc"},
		{"text of number", "text(3)", TypeText, "3"},
		{"number from text", `number("$1,200.50")`, TypeNumber, 1200.5},
		{"round", "round(2.345, 2)", TypeNumber, 2.35},
		{"round default places", "round(2.5)", TypeNumber, 3.0},
		{"abs", "abs(-3)", TypeNumber, 3.0},
		{"min", "min(3, 1, 2)", TypeNumber, 1.0},
		{"max", "max(3, 1, 2)", TypeNumber, 3.0},
		{"sum", "sum(po.lines)", TypeNumber, 42.5},
		{"join", `join(po.lines, "+")`, TypeText, "10+20+12.5"},
		{"first", "first(po.lines)", TypeAny, 10.0},
		{"is_empty text", `is_empty("  ")`, TypeBoolean, true},
		{"is_empty list", "is_empty(po.lines)", TypeBoolean, false},
		{"coalesce", `coalesce(po.missing, "fallback")`, TypeText, "fallback"},
		{"if true branch", `if(po.amount > 1000, "big", "small")`, TypeText, "big"},
		{"if mixed widens", `if(po.urgent, 1, "x")`, TypeAny, 1.0},
		{"function names case-insensitive", "UPPER(po.vendor)", TypeText, "ACME CORP"},
		{"any flows", "po.raw & \"!\"", TypeText, "x!"},
		{"record subfield is any", "po.meta.k", TypeAny, "v"},
		{"bare step is a record", "po", TypeRecord, nil},
	}
	env.types["po.missing_num"] = TypeAny
	env.types["po"] = TypeRecord
	env.types["po.meta.k"] = TypeAny
	env.values["po.meta.k"] = "v"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := ParseExpr(tc.src)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.src, err)
			}
			got, err := e.Check(env)
			if err != nil {
				t.Fatalf("Check(%q): %v", tc.src, err)
			}
			if got != tc.wantType {
				t.Errorf("Check(%q) = %s, want %s", tc.src, got, tc.wantType)
			}
			if tc.name == "bare step is a record" {
				return
			}
			val, err := e.Eval(env)
			if err != nil {
				t.Fatalf("Eval(%q): %v", tc.src, err)
			}
			if val != tc.want {
				t.Errorf("Eval(%q) = %#v, want %#v", tc.src, val, tc.want)
			}
		})
	}
}

// mapEnv's LookupType treats "po" specially only when registered, so the
// bare-step case above registers it explicitly; the scope used by validation
// resolves bare steps on its own (see TestScopeResolvesPaths).

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		wantMsg string
	}{
		{"empty", "  ", "empty"},
		{"only equals", "=", "empty"},
		{"too long", strings.Repeat("1+", MaxExprLen), "too long"},
		{"unclosed string", `"abc`, "closing quote"},
		{"unclosed paren", "(1 + 2", "closing parenthesis"},
		{"dangling operator", "1 +", "ends too early"},
		{"stray character", "1 # 2", "not allowed"},
		{"bad number", "1.2.3", "not a number"},
		{"chained comparison", "1 < 2 < 3", "Compare two values"},
		{"trailing token", "1 2", "Unexpected"},
		{"dot without field", "po.", "field name must follow"},
		{"bad call separator", "upper(1 2)", "comma"},
		{"keyword as value", "and", "needs a value"},
		{"too deep", strings.Repeat("(", maxExprDepth+2) + "1" + strings.Repeat(")", maxExprDepth+2), "nested too deeply"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseExpr(tc.src)
			if err == nil {
				t.Fatalf("ParseExpr(%q) succeeded, want error containing %q", tc.src, tc.wantMsg)
			}
			var ee *ExprError
			if !errors.As(err, &ee) {
				t.Fatalf("error %T is not an *ExprError", err)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error %q does not mention %q", err, tc.wantMsg)
			}
		})
	}
}

func TestCheckErrors(t *testing.T) {
	env := testEnv()
	cases := []struct {
		name    string
		src     string
		wantMsg string
	}{
		{"unknown ref", "po.nope", "does not name a value"},
		{"unknown step", "other.x", "does not name a value"},
		{"text plus number hints concat", `po.vendor + 1`, `Use "&" to join text`},
		{"not on number", "not po.amount", `"not" needs yes/no`},
		{"minus on text", "-po.vendor", "needs a number"},
		{"and on text", `po.vendor and true`, "joins two yes/no values"},
		{"concat list", `po.lines & "x"`, "joins text"},
		{"compare bool with number", "po.urgent = 1", "cannot be compared"},
		{"order booleans", "po.urgent < true", "compares numbers"},
		{"unknown function", "shout(po.vendor)", "not a formula function"},
		{"arity", "upper()", "takes 1 value"},
		{"arity range", "round(1, 2, 3)", "takes 1 to 2 values"},
		{"variadic minimum", "min()", "at least 1 value"},
		{"len of number", "len(3)", "counts text or a list"},
		{"sum of text", `sum("x")`, "adds up a list"},
		{"if needs boolean", `if(1, 2, 3)`, "yes/no test first"},
		{"upper of list", "upper(po.lines)", "works on text"},
		{"subfield of scalar", "po.amount.x", "does not name a value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := ParseExpr(tc.src)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.src, err)
			}
			_, err = e.Check(env)
			if err == nil {
				t.Fatalf("Check(%q) succeeded, want error containing %q", tc.src, tc.wantMsg)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error %q does not mention %q", err, tc.wantMsg)
			}
		})
	}
}

func TestEvalErrors(t *testing.T) {
	env := testEnv()
	env.values["po.raw"] = "not a number"
	cases := []struct {
		name string
		src  string
	}{
		{"divide by zero", "1 / 0"},
		{"modulo by zero", "1 % 0"},
		{"number of junk", "number(po.raw)"},
		{"replace with empty", `replace(po.vendor, "", "x")`},
		{"round too many places", "round(1, 11)"},
		{"overflow", "1" + strings.Repeat("0", 200) + " * 1" + strings.Repeat("0", 200)},
	}
	env.types["po.raw"] = TypeAny
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := ParseExpr(tc.src)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.src, err)
			}
			_, err = e.Eval(env)
			if err == nil {
				t.Fatalf("Eval(%q) succeeded, want error", tc.src)
			}
			if !errors.Is(err, ErrEval) {
				t.Errorf("Eval(%q) error %v does not wrap ErrEval", tc.src, err)
			}
			if got := CodeOf(err); got != CodeBadInput {
				t.Errorf("CodeOf = %s, want bad_input", got)
			}
		})
	}
}

func TestEvalIsDeterministicAndBounded(t *testing.T) {
	env := testEnv()
	e, err := ParseExpr(`upper(po.vendor) & " " & round(sum(po.lines) * 1.1, 2)`)
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.Eval(env)
	if err != nil {
		t.Fatal(err)
	}
	for range 50 {
		got, err := e.Eval(env)
		if err != nil || got != first {
			t.Fatalf("Eval not deterministic: %v, %v vs %v", got, err, first)
		}
	}
	// Text growth is capped, so doubling can never run away.
	env.values["po.vendor"] = strings.Repeat("x", maxTextLen)
	big, err := ParseExpr(`po.vendor & po.vendor`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := big.Eval(env); err == nil {
		t.Fatal("joining past the text cap succeeded")
	}
}

func TestRefs(t *testing.T) {
	e, err := ParseExpr(`if(a.x > 1, b.y & a.x, upper(c.z.w))`)
	if err != nil {
		t.Fatal(err)
	}
	got := e.Refs()
	want := []string{"a.x", "b.y", "c.z.w"}
	if len(got) != len(want) {
		t.Fatalf("Refs = %v, want %v", got, want)
	}
	for i := range want {
		if strings.Join(got[i], ".") != want[i] {
			t.Errorf("Refs[%d] = %v, want %s", i, got[i], want[i])
		}
	}
}

func TestFieldTypeAccepts(t *testing.T) {
	cases := []struct {
		slot, got FieldType
		want      bool
	}{
		{TypeText, TypeText, true},
		{TypeText, TypeNumber, true},
		{TypeText, TypeBoolean, true},
		{TypeText, TypeDate, true},
		{TypeText, TypeList, false},
		{TypeNumber, TypeText, false},
		{TypeNumber, TypeAny, true},
		{TypeBoolean, TypeNumber, false},
		{TypeDate, TypeText, true},
		{TypeDate, TypeNumber, false},
		{TypeList, TypeRecord, false},
		{TypeRecord, TypeNull, true},
		{TypeAny, TypeList, true},
	}
	for _, tc := range cases {
		if got := tc.slot.Accepts(tc.got); got != tc.want {
			t.Errorf("%s.Accepts(%s) = %v, want %v", tc.slot, tc.got, got, tc.want)
		}
	}
}

func TestFunctionNamesSorted(t *testing.T) {
	names := FunctionNames()
	if len(names) != len(functions) {
		t.Fatalf("FunctionNames has %d entries, want %d", len(names), len(functions))
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("FunctionNames not sorted at %d: %v", i, names)
		}
	}
}
