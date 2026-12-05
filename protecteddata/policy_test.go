package protecteddata

import (
	"errors"
	"testing"
)

func TestProtectedParam_Validate(t *testing.T) {
	cases := []struct {
		name    string
		param   ProtectedParam
		wantErr bool
	}{
		{"ssn last4 ok", ProtectedParam{Kind: KindSSN, Projection: ProjectionLast4}, false},
		{"password full ok", ProtectedParam{Kind: KindPassword, Projection: ProjectionFull}, false},
		{"unknown kind", ProtectedParam{Kind: "voiceprint", Projection: ProjectionFull}, true},
		{"projection illegal for kind", ProtectedParam{Kind: KindPassword, Projection: ProjectionLast4}, true},
		{"dob date is not a projection", ProtectedParam{Kind: KindDOB, Projection: ProjectionFull}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.param.Validate()
			if tc.wantErr != (err != nil) {
				t.Fatalf("Validate() err = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.wantErr {
				var invalid *InvalidError
				if !errors.As(err, &invalid) {
					t.Fatalf("Validate() err = %v, want *InvalidError", err)
				}
			}
		})
	}
}

// An unknown kind must fail closed to the most restrictive posture: the model
// never sees it, and no projection is legal.
func TestDefaultPolicy_UnknownKindFailsClosed(t *testing.T) {
	p := DefaultPolicy("made_up_kind")
	if p.Exposure != ExposureExecutionOnly {
		t.Fatalf("unknown kind exposure = %q, want execution_only", p.Exposure)
	}
	if len(p.Allowed) != 0 {
		t.Fatalf("unknown kind allows projections %v, want none", p.Allowed)
	}
}

func TestParseAlias(t *testing.T) {
	cases := []struct {
		in      string
		wantErr bool
	}{
		{"user_ssn", false},
		{"a", false},
		{"member_id_2", false},
		{"", true},
		{"9lives", true},      // must start with a letter
		{"User_SSN", true},    // no upper-case
		{"has-dash", true},    // no dash
		{"123-45-6789", true}, // a value-shaped string is not an alias
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			_, err := ParseAlias(tc.in)
			if tc.wantErr != (err != nil) {
				t.Fatalf("ParseAlias(%q) err = %v, wantErr = %v", tc.in, err, tc.wantErr)
			}
		})
	}
}

func TestParseSlotKey(t *testing.T) {
	cases := []struct {
		in      string
		wantErr bool
	}{
		{"health_insurance.aetna.member_id", false},
		{"ssn", false},
		{"", true},
		{".leading", true},
		{"Trailing.", true},
		{"UPPER.case", true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			_, err := ParseSlotKey(tc.in)
			if tc.wantErr != (err != nil) {
				t.Fatalf("ParseSlotKey(%q) err = %v, wantErr = %v", tc.in, err, tc.wantErr)
			}
		})
	}
}

func TestProtectedAliasList_Validate(t *testing.T) {
	t.Parallel()
	if err := (ProtectedAliasList{Sink: SinkPhoneCounterparty}).Validate(); err != nil {
		t.Fatalf("valid sink rejected: %v", err)
	}
	if err := (ProtectedAliasList{Sink: "carrier_pigeon"}).Validate(); err == nil {
		t.Fatal("an unknown sink was accepted")
	}
}

// The phone sink narrows every kind to the least it can disclose, and refuses a
// kind it can only carry whole.
func TestSinkProjection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		sink   Sink
		kind   Kind
		want   Projection
		wantOK bool
	}{
		{name: "ssn narrows to last4", sink: SinkPhoneCounterparty, kind: KindSSN, want: ProjectionLast4, wantOK: true},
		{name: "gov id narrows to last4", sink: SinkPhoneCounterparty, kind: KindGovID, want: ProjectionLast4, wantOK: true},
		{name: "dob has no last4 and falls to exists", sink: SinkPhoneCounterparty, kind: KindDOB, want: ProjectionExists, wantOK: true},
		{name: "document falls to exists", sink: SinkPhoneCounterparty, kind: KindDocument, want: ProjectionExists, wantOK: true},
		{name: "password is full only", sink: SinkPhoneCounterparty, kind: KindPassword},
		{name: "otp is full only", sink: SinkPhoneCounterparty, kind: KindOTP},
		{name: "unknown kind fails closed", sink: SinkPhoneCounterparty, kind: Kind("mystery")},
		{name: "api field declares its projection per param", sink: SinkAPIField, kind: KindSSN},
		{name: "browser field declares its projection per param", sink: SinkBrowserField, kind: KindSSN},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := SinkProjection(tc.sink, tc.kind)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("SinkProjection(%q, %q) = %q, %v; want %q, %v", tc.sink, tc.kind, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
