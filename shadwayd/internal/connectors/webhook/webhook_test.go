package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"
	"time"
)

func TestDeriveSecret(t *testing.T) {
	key := []byte("k")
	a, b := DeriveSecret(key, "sub_1"), DeriveSecret(key, "sub_2")
	if a == b || a != DeriveSecret(key, "sub_1") || len(a) > 128 {
		t.Fatal("derived secrets must be stable per subscription and distinct across them")
	}
	if DeriveSecret(key, "a", "bc") == DeriveSecret(key, "ab", "c") {
		t.Error("parts must be separated")
	}
	if !EqualSecret(a, a) || EqualSecret(a, b) || EqualSecret("", "") {
		t.Error("EqualSecret")
	}
}

func TestVerifyHMAC(t *testing.T) {
	secret, body := []byte("s3cret"), []byte(`{"x":1}`)
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	sum := m.Sum(nil)
	cases := []struct {
		name    string
		sig     string
		enc     Encoding
		wantErr bool
	}{
		{name: "hex", sig: hex.EncodeToString(sum), enc: Hex},
		{name: "prefixed hex", sig: "sha256=" + hex.EncodeToString(sum), enc: Hex},
		{name: "base64", sig: base64.StdEncoding.EncodeToString(sum), enc: Base64},
		{name: "tampered", sig: hex.EncodeToString(append(sum[:len(sum)-1], 0)), enc: Hex, wantErr: true},
		{name: "empty", sig: "", enc: Hex, wantErr: true},
		{name: "garbage", sig: "zz", enc: Hex, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyHMAC(secret, body, tc.sig, SHA256, tc.enc)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestCheckTimestamp(t *testing.T) {
	now := time.Unix(1000, 0)
	if CheckTimestamp(now.Add(-4*time.Minute), now, 5*time.Minute) != nil {
		t.Error("inside tolerance rejected")
	}
	if CheckTimestamp(now.Add(-6*time.Minute), now, 5*time.Minute) == nil {
		t.Error("outside tolerance accepted")
	}
}
