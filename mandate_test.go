package shadway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/source"
)

func TestMandateValidateRejectsMalformedPolicy(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*Mandate){
		"duplicate source grant": func(m *Mandate) {
			m.Sources = append(m.Sources, SourceGrant{SourceInstanceID: "src_gmail_1"})
		},
		"empty source grant": func(m *Mandate) {
			m.Sources = append(m.Sources, SourceGrant{})
		},
		"negative global action limit": func(m *Mandate) { m.Limits.MaxActions = -1 },
		"negative escalation":          func(m *Mandate) { m.Escalation.ConsecutiveFailures = -1 },
		"spend escalation at hard cap": func(m *Mandate) { m.Escalation.SpendAboveMinor = m.Limits.MaxSpendMinor },
		"malformed approval-required action": func(m *Mandate) {
			m.Escalation.RequireApproval = []string{"send"}
		},
		"duplicate approval-required action": func(m *Mandate) {
			m.Escalation.RequireApproval = []string{"browser.cancel", "browser.cancel"}
		},
		"approval-required action outside granted capabilities": func(m *Mandate) {
			m.Capabilities = []string{"browser"}
			m.Escalation.RequireApproval = []string{"email.send"}
		},
		"partial rolling rate": func(m *Mandate) {
			m.Limits.PerCapability[0].MaxPerWindow = 2
		},
		"duplicate capability limit": func(m *Mandate) {
			m.Limits.PerCapability = append(m.Limits.PerCapability, m.Limits.PerCapability[0])
		},
		"empty capability limit": func(m *Mandate) {
			m.Limits.PerCapability = []CapabilityLimit{{Capability: "email"}}
		},
		"missing quiet-hours timezone": func(m *Mandate) {
			m.Limits.PerCapability[0].Quiet.TimeZone = ""
		},
		"invalid quiet-hours timezone": func(m *Mandate) {
			m.Limits.PerCapability[0].Quiet.TimeZone = "Mars/Olympus_Mons"
		},
		"invalid quiet-hours minute": func(m *Mandate) {
			m.Limits.PerCapability[0].Quiet.StartMinute = -1
		},
		"inverted constraint": func(m *Mandate) {
			minVal, maxVal := 10.0, 1.0
			m.Success = []Constraint{{Key: "price", Min: &minVal, Max: &maxVal}}
		},
		"non-finite constraint": func(m *Mandate) {
			nan := math.NaN()
			m.Success = []Constraint{{Key: "price", Max: &nan}}
		},
		"duplicate constraint key": func(m *Mandate) {
			m.Success = []Constraint{{Key: "status"}, {Key: "status"}}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := sampleMandate()
			mutate(&m)
			if err := m.Validate(); err == nil {
				t.Fatal("Validate accepted malformed policy")
			}
			if _, err := m.Sign(newHMACSigner()); err == nil {
				t.Fatal("Sign sealed malformed policy")
			}
		})
	}
}

// hmacSigner is a real, deterministic [Signer] for tests: it authenticates
// mandate bytes with keyed HMAC-SHA256 over a small registry of keys. Real
// cryptography (not a stub that always says "ok") is the point — these tests must
// actually exercise tamper detection, unknown-key rejection, and the invariant
// that KeyID is not a forgery lever.
type hmacSigner struct {
	keys      map[string][]byte // keyID -> secret
	activeKey string            // the key Sign uses
}

func newHMACSigner() hmacSigner {
	return hmacSigner{
		keys: map[string][]byte{
			"k1": []byte("primary-signing-key-0001"),
			"k2": []byte("secondary-signing-key-002"),
		},
		activeKey: "k1",
	}
}

func (s hmacSigner) Sign(payload []byte) ([]byte, string, error) {
	key, ok := s.keys[s.activeKey]
	if !ok {
		return nil, "", errors.New("hmacSigner: no active key")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return mac.Sum(nil), s.activeKey, nil
}

func (s hmacSigner) Verify(payload, sig []byte, keyID string) error {
	key, ok := s.keys[keyID]
	if !ok {
		return errors.New("hmacSigner: unknown key " + keyID)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return errors.New("hmacSigner: signature mismatch")
	}
	return nil
}

// sampleMandate is a fully-populated, unsigned mandate — the input an issuer
// would hand to Sign.
func sampleMandate() Mandate {
	maxOffer := 400.0
	return Mandate{
		ID:           "mnd_1",
		Version:      1,
		TaskID:       "task_1",
		Principal:    "user_42",
		Subject:      "hulu",
		Capabilities: []string{"browser"},
		Sources: []SourceGrant{
			{SourceInstanceID: "src_gmail_1", Scope: source.Scope{Include: map[string][]string{"labels": {"hulu"}}}},
		},
		Allow: []Rule{
			{ID: "a1", Action: "cancel_subscription"},
			{ID: "a2", Action: "accept_offer", SpendBearing: true,
				Constraints: []Constraint{{Key: "amount_minor", Max: &maxOffer}}},
		},
		Deny: []Rule{{ID: "d1", Action: "change_password"}},
		Limits: Limits{
			MaxSpendMinor: 500, MaxActions: 20,
			// Per-capability temporal ceilings are authority too — the tamper suite
			// covers widening them.
			PerCapability: []CapabilityLimit{
				{Capability: "browser", MaxActions: 5, Quiet: &QuietHours{StartMinute: 540, EndMinute: 1020, TimeZone: "UTC"}},
			},
		},
		// Escalation, Success, and Deadline are Phase 5 authority over BEHAVIOR and
		// the OUTCOME: when to ask a human, what counts as achieving the goal, and by
		// when it is due. All ride the signed bytes, so the tamper suite covers them
		// alongside the spend cap and the rules.
		Escalation: Escalation{SpendAboveMinor: 300, ConsecutiveFailures: 3},
		Success:    []Constraint{{Key: "subscription_status", OneOf: []any{"cancelled"}}},
		ExpiresAt:  time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		Deadline:   time.Date(2029, 6, 1, 0, 0, 0, 0, time.UTC),
	}
}

// A mandate's signature must survive the trip through storage. An empty but
// non-nil RequireApproval made Escalation non-zero when signed and zero when
// read back, so the stored mandate failed verification on its first load.
func TestSignatureSurvivesAStorageRoundTrip(t *testing.T) {
	s := newHMACSigner()
	m := sampleMandate()
	m.Escalation = Escalation{RequireApproval: []string{}}
	signed, err := m.Sign(s)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	var loaded Mandate
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	if err := loaded.Verify(s); err != nil {
		t.Fatalf("stored mandate no longer verifies: %v", err)
	}
}

func TestSignThenVerify(t *testing.T) {
	s := newHMACSigner()

	signed, err := sampleMandate().Sign(s)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if len(signed.Signature) == 0 {
		t.Fatal("Sign left Signature empty")
	}
	if signed.KeyID != "k1" {
		t.Fatalf("KeyID = %q, want the active key %q", signed.KeyID, "k1")
	}
	if err := signed.Verify(s); err != nil {
		t.Fatalf("Verify of a freshly signed mandate failed: %v", err)
	}
}

func TestSignDoesNotMutateInput(t *testing.T) {
	s := newHMACSigner()
	original := sampleMandate()

	if _, err := original.Sign(s); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	// Sign takes a value receiver and returns a copy; the caller's mandate must be
	// untouched so an issuer can inspect or re-sign it deliberately.
	if len(original.Signature) != 0 || original.KeyID != "" {
		t.Fatalf("Sign mutated its input: Signature=%v KeyID=%q", original.Signature, original.KeyID)
	}
}

func TestVerifyRejectsUnsigned(t *testing.T) {
	s := newHMACSigner()
	if err := sampleMandate().Verify(s); err == nil {
		t.Fatal("Verify accepted an unsigned mandate; unsigned must never carry authority")
	}
}

// TestTamperIsDetected is the reason the chain of trust exists: any change to a
// signed mandate's authority must invalidate its signature.
func TestTamperIsDetected(t *testing.T) {
	s := newHMACSigner()
	signed, err := sampleMandate().Sign(s)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	cases := map[string]func(m *Mandate){
		"widen spend limit": func(m *Mandate) { m.Limits.MaxSpendMinor = 1_000_000 },
		"raise action cap":  func(m *Mandate) { m.Limits.MaxActions = 9999 },
		"raise read-action cap": func(m *Mandate) {
			// Read budgets are signed authority like every other limit: widening how
			// much the agent may read must break the seal.
			m.Limits.MaxReadActions = 9999
		},
		"raise retrieval count cap": func(m *Mandate) { m.Limits.MaxRetrievals = 9999 },
		"raise retrieval spend cap": func(m *Mandate) { m.Limits.MaxRetrievalSpendNanoUSD = 9_000_000_000 },
		"add an allow rule":         func(m *Mandate) { m.Allow = append(m.Allow, Rule{ID: "evil", Action: "wire_transfer"}) },
		"widen capabilities": func(m *Mandate) {
			// Capability scope IS authority; granting a new namespace must break the seal.
			m.Capabilities = append(m.Capabilities, "payments")
		},
		"drop a deny rule": func(m *Mandate) { m.Deny = nil },
		"widen source scope": func(m *Mandate) {
			// Source scope is authority: widening a grant to the whole mailbox must
			// break the seal.
			m.Sources = []SourceGrant{{SourceInstanceID: "src_gmail_1"}}
		},
		"add a source": func(m *Mandate) {
			m.Sources = append(slices.Clone(m.Sources), SourceGrant{SourceInstanceID: "src_public_web_org"})
		},
		"unmark a spend-bearing rule": func(m *Mandate) {
			// Clearing SpendBearing would let actions omit their amount and dodge the
			// spend cap — it is authority, so it must be under the seal.
			m.Allow[1].SpendBearing = false
		},
		"widen a constraint": func(m *Mandate) {
			// Replace (never mutate through) the shared Constraints slice: drop the Max
			// bound while keeping the same key.
			m.Allow[1].Constraints = []Constraint{{Key: "amount_minor"}}
		},
		"extend expiry": func(m *Mandate) { m.ExpiresAt = m.ExpiresAt.AddDate(100, 0, 0) },
		"move the deadline": func(m *Mandate) {
			// Deadline is informational, but it is still authority over the objective the
			// planner is told to hit — moving it must break the seal.
			m.Deadline = m.Deadline.AddDate(1, 0, 0)
		},
		"loosen a success criterion": func(m *Mandate) {
			// Widening what counts as success (drop the OneOf: now ANY status "succeeds")
			// is authority over the outcome — it must be under the signature.
			m.Success = []Constraint{{Key: "subscription_status"}}
		},
		"drop success criteria": func(m *Mandate) { m.Success = nil },
		"raise a per-capability action cap": func(m *Mandate) {
			// A per-capability ceiling is authority scoped to a namespace — widening it
			// must break the seal like any other limit.
			m.Limits.PerCapability = []CapabilityLimit{{Capability: "browser", MaxActions: 9999}}
		},
		"widen quiet hours": func(m *Mandate) {
			m.Limits.PerCapability = []CapabilityLimit{
				{Capability: "browser", MaxActions: 5, Quiet: &QuietHours{StartMinute: 0, EndMinute: 1440, TimeZone: "UTC"}},
			}
		},
		"raise the spend escalation threshold": func(m *Mandate) {
			// Raising the "ask a human" line lets larger spends through unescalated — it
			// is authority over behavior, so it is under the signature.
			m.Escalation.SpendAboveMinor = 1_000_000
		},
		"drop escalation":  func(m *Mandate) { m.Escalation = Escalation{} },
		"swap the subject": func(m *Mandate) { m.Subject = "netflix" },
		"bump the version": func(m *Mandate) { m.Version = 99 },
		"forge signature":  func(m *Mandate) { m.Signature[0] ^= 0xFF },
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			victim := signed
			// Deep-copy the mutable slices so one case cannot corrupt another.
			victim.Allow = slices.Clone(signed.Allow)
			victim.Deny = slices.Clone(signed.Deny)
			victim.Capabilities = slices.Clone(signed.Capabilities)
			victim.Success = slices.Clone(signed.Success)
			victim.Limits.PerCapability = slices.Clone(signed.Limits.PerCapability)
			victim.Signature = slices.Clone(signed.Signature)
			tamper(&victim)
			if err := victim.Verify(s); err == nil {
				t.Fatalf("tampering %q was NOT detected — the signature must cover this field", name)
			}
		})
	}
}

// TestVerifyRejectsUnknownKey covers a mandate that names a key the verifier does
// not hold: it must be refused, not trusted on the strength of its own KeyID.
func TestVerifyRejectsUnknownKey(t *testing.T) {
	s := newHMACSigner()
	signed, err := sampleMandate().Sign(s)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	signed.KeyID = "attacker-controlled-key"
	if err := signed.Verify(s); err == nil {
		t.Fatal("Verify trusted a mandate naming an unknown key")
	}
}

// TestKeyIDIsNotAForgeryLever proves the documented safety of leaving KeyID out
// of the signed bytes: pointing a genuine signature at a DIFFERENT trusted key
// does not make it verify, because the signature was produced under the original
// key's secret.
func TestKeyIDIsNotAForgeryLever(t *testing.T) {
	s := newHMACSigner() // holds both k1 and k2
	signed, err := sampleMandate().Sign(s)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if signed.KeyID != "k1" {
		t.Fatalf("precondition: expected signing under k1, got %q", signed.KeyID)
	}
	signed.KeyID = "k2" // a real, trusted key — but not the one that signed
	if err := signed.Verify(s); err == nil {
		t.Fatal("a signature made under k1 verified under k2; KeyID substitution forged authority")
	}
}

// TestSigningBytesExcludeSignatureAndKeyID pins the invariant Sign/Verify rely on:
// re-canonicalizing a signed mandate yields the same bytes that were signed, so
// verification is stable and re-signing is idempotent.
func TestSigningBytesExcludeSignatureAndKeyID(t *testing.T) {
	s := newHMACSigner()
	m := sampleMandate()

	preBytes, err := m.SigningBytes()
	if err != nil {
		t.Fatalf("SigningBytes (pre-sign): %v", err)
	}
	signed, err := m.Sign(s)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	postBytes, err := signed.SigningBytes()
	if err != nil {
		t.Fatalf("SigningBytes (post-sign): %v", err)
	}
	if string(preBytes) != string(postBytes) {
		t.Fatal("SigningBytes changed after signing; Signature/KeyID leaked into the signed payload")
	}
}
