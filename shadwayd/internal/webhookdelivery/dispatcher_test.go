package webhookdelivery

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/netip"
	"strings"
	"testing"
)

func TestSignatureCoversDeliveryTimestampAndExactBody(t *testing.T) {
	secret := []byte("01234567890123456789012345678901")
	token := "whsec_" + base64.RawURLEncoding.EncodeToString(secret)
	decoded, err := decodeSecret(token)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"type":"mandate.created"}`)
	header := signature([][]byte{decoded}, "whd_ABC", 1234, body)
	_, sigHex, ok := strings.Cut(header, "v1=")
	if !ok {
		t.Fatalf("signature header=%q", header)
	}
	h := hmac.New(sha256.New, secret)
	h.Write([]byte("whd_ABC.1234."))
	h.Write(body)
	if sigHex != hex.EncodeToString(h.Sum(nil)) {
		t.Fatal("signature did not cover the specified exact bytes")
	}
}

func TestSignatureIncludesEveryActiveRotationSecret(t *testing.T) {
	body := []byte(`{"type":"mandate.created"}`)
	header := signature([][]byte{
		[]byte("01234567890123456789012345678901"),
		[]byte("abcdefghijklmnopqrstuvwxyzABCDEF"),
	}, "whd_ABC", 1234, body)
	if got := strings.Count(header, "v1="); got != 2 {
		t.Fatalf("signature header has %d v1 values: %q", got, header)
	}
}

func TestWebhookPublicIPRejectsSpecialUseRanges(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "10.0.0.1", "100.64.0.1", "192.0.2.1", "198.18.0.1", "2001:db8::1", "fc00::1"} {
		if webhookPublicIP(netip.MustParseAddr(raw)) {
			t.Errorf("accepted special-use address %s", raw)
		}
	}
	if !webhookPublicIP(netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("rejected ordinary public address")
	}
}
