package shadway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

func protectedSpec(p *protecteddata.ProtectedParam, typ ParamType) ActionSpec {
	return ActionSpec{
		Name:        "insurance.verify",
		Description: "verify a member id",
		Params: []ParamSpec{{
			Key:         "member_id",
			Type:        typ,
			Required:    true,
			Description: "the member id alias",
			Protected:   p,
		}},
	}
}

func TestVocabulary_ProtectedParam(t *testing.T) {
	good := &protecteddata.ProtectedParam{Kind: protecteddata.KindInsuranceMemberID, Projection: protecteddata.ProjectionFull}

	t.Run("valid on a string param", func(t *testing.T) {
		if _, err := NewVocabulary(protectedSpec(good, ParamString)); err != nil {
			t.Fatalf("NewVocabulary: %v", err)
		}
	})

	t.Run("rejected on a non-string param", func(t *testing.T) {
		if _, err := NewVocabulary(protectedSpec(good, ParamInteger)); err == nil {
			t.Fatal("NewVocabulary accepted a protected non-string param, want error")
		}
	})

	t.Run("rejected when the sidecar is malformed", func(t *testing.T) {
		bad := &protecteddata.ProtectedParam{Kind: protecteddata.KindPassword, Projection: protecteddata.ProjectionLast4}
		if _, err := NewVocabulary(protectedSpec(bad, ParamString)); err == nil {
			t.Fatal("NewVocabulary accepted an illegal projection, want error")
		}
	})
}

// A protected param carries an alias, never a value. checkValue must reject a
// value-shaped string and accept a well-formed alias.
func TestCheckValue_ProtectedParamAliasShape(t *testing.T) {
	spec := ParamSpec{
		Key:       "member_id",
		Type:      ParamString,
		Protected: &protecteddata.ProtectedParam{Kind: protecteddata.KindInsuranceMemberID, Projection: protecteddata.ProjectionFull},
	}

	if v := spec.ValidateValue("user_member_id"); len(v) != 0 {
		t.Fatalf("well-formed alias rejected: %v", v)
	}
	if v := spec.ValidateValue("W123-45-6789"); len(v) == 0 {
		t.Fatal("value-shaped string accepted for a protected param, want a violation")
	}
}

// Execution.Protected is json:"-", so an Execution never carries a protected
// value into any serialized surface, even when the map holds live plaintext.
func TestExecution_ProtectedNeverMarshaled(t *testing.T) {
	secret := "123-45-6789"
	exec := Execution{
		Protected: map[string]protecteddata.Plaintext{
			"user_ssn": protecteddata.NewPlaintext([]byte(secret)),
		},
	}
	b, err := json.Marshal(exec)
	if err != nil {
		t.Fatalf("marshal Execution: %v", err)
	}
	if strings.Contains(string(b), secret) {
		t.Fatalf("marshaled Execution leaked the protected value: %s", b)
	}
	if strings.Contains(string(b), "user_ssn") {
		t.Fatalf("marshaled Execution leaked the alias key: %s", b)
	}
}

func protectedListSpec(l *protecteddata.ProtectedAliasList, typ ParamType) ActionSpec {
	return ActionSpec{
		Name:        "phone.call",
		Description: "place a call",
		Params: []ParamSpec{{
			Key:           "protected_aliases",
			Type:          typ,
			Description:   "aliases the call may use",
			MaxLen:        4,
			ProtectedList: l,
		}},
	}
}

func TestVocabulary_ProtectedAliasList(t *testing.T) {
	good := &protecteddata.ProtectedAliasList{Sink: protecteddata.SinkPhoneCounterparty}

	t.Run("valid on a string list", func(t *testing.T) {
		if _, err := NewVocabulary(protectedListSpec(good, ParamStringList)); err != nil {
			t.Fatalf("NewVocabulary: %v", err)
		}
	})

	t.Run("rejected on a non-list param", func(t *testing.T) {
		if _, err := NewVocabulary(protectedListSpec(good, ParamString)); err == nil {
			t.Fatal("NewVocabulary accepted a protected alias list on a string param, want error")
		}
	})

	t.Run("rejected when the sidecar is malformed", func(t *testing.T) {
		bad := &protecteddata.ProtectedAliasList{Sink: "carrier_pigeon"}
		if _, err := NewVocabulary(protectedListSpec(bad, ParamStringList)); err == nil {
			t.Fatal("NewVocabulary accepted an unknown sink, want error")
		}
	})

	t.Run("rejected alongside a single protected sidecar", func(t *testing.T) {
		spec := protectedListSpec(good, ParamStringList)
		spec.Params[0].Protected = &protecteddata.ProtectedParam{
			Kind: protecteddata.KindSSN, Projection: protecteddata.ProjectionLast4,
		}
		if _, err := NewVocabulary(spec); err == nil {
			t.Fatal("NewVocabulary accepted both protected sidecars on one param, want error")
		}
	})
}

// Every entry of a protected alias list must be an alias. One value-shaped entry
// rejects the whole param, so nothing value-shaped reaches the broker.
func TestCheckValue_ProtectedAliasListShape(t *testing.T) {
	spec := ParamSpec{
		Key:           "protected_aliases",
		Type:          ParamStringList,
		ProtectedList: &protecteddata.ProtectedAliasList{Sink: protecteddata.SinkPhoneCounterparty},
	}
	if v := checkValue(spec, []any{"identity_ssn", "member_id"}); len(v) != 0 {
		t.Fatalf("well-formed aliases rejected: %+v", v)
	}
	if v := checkValue(spec, []any{"identity_ssn", "123-45-6789"}); len(v) != 1 || v[0].Code != ViolationInvalidValue {
		t.Fatalf("violations = %+v, want one invalid_value", v)
	}
}
