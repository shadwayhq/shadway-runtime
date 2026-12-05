package release

import "testing"

// TestCoerce proves the shape layer is the structural boundary on what may cross: a
// value that fits the declared bounded shape is accepted in canonical form, and one
// that does not is rejected regardless of what the model intended.
func TestCoerce(t *testing.T) {
	cases := []struct {
		name  string
		value any
		shape Shape
		enum  []string
		want  any
		ok    bool
	}{
		{name: "bool true", value: true, shape: ShapeBoolean, want: true, ok: true},
		{name: "bool from yes", value: "yes", shape: ShapeBoolean, want: true, ok: true},
		{name: "bool from prose", value: "it depends", shape: ShapeBoolean, ok: false},
		{name: "number float", value: 42.0, shape: ShapeNumber, want: 42.0, ok: true},
		{name: "number from string", value: "18", shape: ShapeNumber, want: 18.0, ok: true},
		{name: "number from prose", value: "about twenty", shape: ShapeNumber, ok: false},
		{name: "date iso", value: "2026-01-01", shape: ShapeDate, want: "2026-01-01", ok: true},
		{name: "date prose rejected", value: "January 1st sometime", shape: ShapeDate, ok: false},
		{name: "date timestamp rejected", value: "2026-01-01T10:00:00Z", shape: ShapeDate, ok: false},
		{name: "enum member", value: "gold", shape: ShapeEnum, enum: []string{"gold", "silver"}, want: "gold", ok: true},
		{name: "enum outsider", value: "platinum", shape: ShapeEnum, enum: []string{"gold", "silver"}, ok: false},
		{name: "short id", value: "UA7X29", shape: ShapeShortID, want: "UA7X29", ok: true},
		{name: "short id too long", value: string(make([]byte, 65)), shape: ShapeShortID, ok: false},
		{name: "short id with newline", value: "ok\nleak", shape: ShapeShortID, ok: false},
		{name: "text never coerces", value: "anything", shape: ShapeText, ok: false},
		{name: "none never coerces", value: "anything", shape: ShapeNone, ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := coerce(tc.value, tc.shape, tc.enum)
			if ok != tc.ok {
				t.Fatalf("coerce(%v, %q) ok = %v, want %v", tc.value, tc.shape, ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Fatalf("coerce(%v, %q) = %v, want %v", tc.value, tc.shape, got, tc.want)
			}
		})
	}
}

// TestShapeBounded proves only the narrow shapes are releasable; text and none are
// not.
func TestShapeBounded(t *testing.T) {
	for _, s := range []Shape{ShapeBoolean, ShapeNumber, ShapeDate, ShapeEnum, ShapeShortID} {
		if !s.Bounded() {
			t.Errorf("%q should be bounded", s)
		}
	}
	for _, s := range []Shape{ShapeText, ShapeNone, Shape("wat")} {
		if s.Bounded() {
			t.Errorf("%q should not be bounded", s)
		}
	}
}
