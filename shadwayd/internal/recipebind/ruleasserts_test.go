package recipebind

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Small assertion helpers for the rules tests, so the tests read as claims
// without a test library.

func tMsg(msg []any) string {
	if len(msg) == 0 {
		return ""
	}
	return fmt.Sprint(msg...) + ": "
}

func tEq(t *testing.T, want, got any, msg ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Errorf("%swant %#v, got %#v", tMsg(msg), want, got)
	}
}

func tEqNow(t *testing.T, want, got any, msg ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%swant %#v, got %#v", tMsg(msg), want, got)
	}
}

func tNe(t *testing.T, a, b any, msg ...any) {
	t.Helper()
	if reflect.DeepEqual(a, b) {
		t.Errorf("%sboth are %#v", tMsg(msg), a)
	}
}

func tOK(t *testing.T, cond bool, msg ...any) {
	t.Helper()
	if !cond {
		t.Errorf("%sexpected true", tMsg(msg))
	}
}

func tOKNow(t *testing.T, cond bool, msg ...any) {
	t.Helper()
	if !cond {
		t.Fatalf("%sexpected true", tMsg(msg))
	}
}

func tNoErr(t *testing.T, err error, msg ...any) {
	t.Helper()
	if err != nil {
		t.Fatalf("%sunexpected error: %v", tMsg(msg), err)
	}
}

func tErrIs(t *testing.T, err, target error, msg ...any) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Errorf("%serror %v is not %v", tMsg(msg), err, target)
	}
}

func tHas(t *testing.T, s, sub string, msg ...any) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Errorf("%s%q does not contain %q", tMsg(msg), s, sub)
	}
}

func tLen(t *testing.T, v any, n int, msg ...any) {
	t.Helper()
	if l := reflect.ValueOf(v).Len(); l != n {
		t.Fatalf("%slength %d, want %d: %#v", tMsg(msg), l, n, v)
	}
}

func tZero(t *testing.T, v any, msg ...any) {
	t.Helper()
	if v != nil && !reflect.ValueOf(v).IsZero() {
		t.Errorf("%sexpected zero, got %#v", tMsg(msg), v)
	}
}

func tNil(t *testing.T, v any, msg ...any) {
	t.Helper()
	if v != nil && !reflect.ValueOf(v).IsNil() {
		t.Errorf("%sexpected nil, got %#v", tMsg(msg), v)
	}
}
