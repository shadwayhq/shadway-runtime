package composio

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"testing"
	"time"
)

const testSecret = "whsec_dGVzdC1zZWNyZXQtMzItYnl0ZXMtbG9uZy1lbm91Z2g="

func signedAt(t *testing.T, id string, body []byte, at time.Time) (timestamp, signature string) {
	t.Helper()
	timestamp = strconv.FormatInt(at.Unix(), 10)
	signature, err := SignWebhook(testSecret, id, timestamp, body)
	if err != nil {
		t.Fatalf("SignWebhook: %v", err)
	}
	return timestamp, signature
}

func TestVerifyWebhook(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	body := []byte(`{"metadata":{"trigger_slug":"X"}}`)
	ts, sig := signedAt(t, "msg_1", body, now)

	cases := []struct {
		name      string
		id        string
		timestamp string
		signature string
		body      []byte
		now       time.Time
		wantErr   error // nil = must verify
	}{
		{"valid", "msg_1", ts, sig, body, now, nil},
		{"valid within tolerance", "msg_1", ts, sig, body, now.Add(WebhookTolerance - time.Second), nil},
		{"missing signature", "msg_1", ts, "", body, now, ErrNoSignature},
		{"missing timestamp", "msg_1", "", sig, body, now, ErrBadTimestamp},
		{"garbage timestamp", "msg_1", "not-unix", sig, body, now, ErrBadTimestamp},
		{"stale delivery", "msg_1", ts, sig, body, now.Add(WebhookTolerance + time.Minute), ErrStaleDelivery},
		{"future delivery", "msg_1", ts, sig, body, now.Add(-WebhookTolerance - time.Minute), ErrStaleDelivery},
		{"tampered body", "msg_1", ts, sig, []byte(`{"metadata":{"trigger_slug":"EVIL"}}`), now, ErrNoMatch},
		{"wrong id", "msg_2", ts, sig, body, now, ErrNoMatch},
		{"unversioned signature token", "msg_1", ts, "nocomma", body, now, ErrNoMatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := VerifyWebhook(testSecret, tc.id, tc.timestamp, tc.signature, tc.body, tc.now)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("VerifyWebhook = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("VerifyWebhook = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestVerifyWebhookSurvivesSecretRotation: during rotation the vendor signs
// with both keys; a match on ANY versioned signature is a pass.
func TestVerifyWebhookSurvivesSecretRotation(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_770_000_000, 0)
	body := []byte(`{}`)
	ts, oldSig := signedAt(t, "msg_1", body, now)
	header := "v1,definitely-not-valid " + "v1," + oldSig[3:]
	if err := VerifyWebhook(testSecret, "msg_1", ts, header, body, now); err != nil {
		t.Fatalf("VerifyWebhook with rotated multi-signature header = %v, want nil", err)
	}
}

// TestVerifyWebhookAcceptsBothSecretForms pins the two key derivations the
// runtime must honor: Composio's raw secret used verbatim (computed here the
// way its SDKs do, independent of SignWebhook), and a Standard Webhooks whsec_
// secret whose base64 payload is the key.
func TestVerifyWebhookAcceptsBothSecretForms(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_770_000_000, 0)
	ts := strconv.FormatInt(now.Unix(), 10)
	body := []byte(`{"metadata":{"trigger_slug":"X"}}`)

	raw := "4d65fa633c39351895bfef9764758b284f949fe40478ec66cafee219262d9c6b"
	mac := hmac.New(sha256.New, []byte(raw))
	mac.Write([]byte("msg_1." + ts + "." + string(body)))
	rawSig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if err := VerifyWebhook(raw, "msg_1", ts, rawSig, body, now); err != nil {
		t.Fatalf("raw secret: %v", err)
	}
	// The same key material in whsec_ form is the same key: the prefix selects
	// the decoding, never a different secret.
	if err := VerifyWebhook("whsec_"+base64.StdEncoding.EncodeToString([]byte(raw)), "msg_1", ts, rawSig, body, now); err != nil {
		t.Fatalf("whsec_ form of the raw secret: %v", err)
	}
	if err := VerifyWebhook("whsec_"+base64.StdEncoding.EncodeToString([]byte("other")), "msg_1", ts, rawSig, body, now); !errors.Is(err, ErrNoMatch) {
		t.Fatalf("different whsec_ key = %v, want ErrNoMatch", err)
	}

	decoded := []byte("test-secret-32-bytes-long-enough")
	mac = hmac.New(sha256.New, decoded)
	mac.Write([]byte("msg_2." + ts + "." + string(body)))
	whsecSig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if err := VerifyWebhook(testSecret, "msg_2", ts, whsecSig, body, now); err != nil {
		t.Fatalf("whsec_ secret: %v", err)
	}
	if err := VerifyWebhook("", "msg_2", ts, whsecSig, body, now); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("empty secret = %v, want ErrNoSecret", err)
	}
}

func TestVerifyWebhookRejectsBadSecret(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_770_000_000, 0)
	ts := strconv.FormatInt(now.Unix(), 10)
	if err := VerifyWebhook("whsec_%%%not-base64", "msg_1", ts, "v1,sig", []byte(`{}`), now); err == nil {
		t.Fatal("VerifyWebhook accepted an undecodable secret")
	}
}
