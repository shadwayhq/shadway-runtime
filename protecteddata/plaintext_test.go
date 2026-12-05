package protecteddata

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestPlaintext_MarshalJSONAlwaysErrors(t *testing.T) {
	p := NewPlaintext([]byte("123-45-6789"))
	if _, err := json.Marshal(p); !errors.Is(err, errMarshalPlaintext) {
		t.Fatalf("marshal Plaintext: got err %v, want errMarshalPlaintext", err)
	}
}

// A struct that carries a Plaintext without a json:"-" tag must fail to marshal,
// not silently emit the value. This is the loud failure that catches a sink
// which forgot to exclude the field.
func TestPlaintext_StructFieldMarshalFails(t *testing.T) {
	type carrier struct {
		Secret Plaintext `json:"secret"`
	}
	secret := []byte("hunter2")
	_, err := json.Marshal(carrier{Secret: NewPlaintext(secret)})
	if err == nil {
		t.Fatal("marshal struct with Plaintext field: got nil err, want failure")
	}
	if !errors.Is(err, errMarshalPlaintext) {
		t.Fatalf("marshal struct with Plaintext field: got %v, want errMarshalPlaintext", err)
	}
}

func TestPlaintext_StringAndGoStringRedact(t *testing.T) {
	secret := "top-secret-value"
	p := NewPlaintext([]byte(secret))
	if got := p.String(); strings.Contains(got, secret) || got != "[protected]" {
		t.Fatalf("String() = %q, want %q", got, "[protected]")
	}
	if got := p.GoString(); strings.Contains(got, secret) {
		t.Fatalf("GoString() = %q, leaks the value", got)
	}
}

func TestPlaintext_BytesLenClear(t *testing.T) {
	raw := []byte("abcd")
	p := NewPlaintext(raw)
	if p.Len() != 4 {
		t.Fatalf("Len() = %d, want 4", p.Len())
	}
	if !bytes.Equal(p.Bytes(), []byte("abcd")) {
		t.Fatalf("Bytes() = %q, want abcd", p.Bytes())
	}
	p.Clear()
	if !bytes.Equal(p.Bytes(), []byte{0, 0, 0, 0}) {
		t.Fatalf("after Clear, Bytes() = %v, want all zero", p.Bytes())
	}
	// Clear zeroes the caller's slice too, because Plaintext takes ownership of it.
	if !bytes.Equal(raw, []byte{0, 0, 0, 0}) {
		t.Fatalf("Clear did not zero the underlying slice: %v", raw)
	}
}
