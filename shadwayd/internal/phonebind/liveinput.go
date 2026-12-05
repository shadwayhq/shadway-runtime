package phonebind

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// cmdDeliverInput pushes an answered input need's value into the live call. The
// phone driver enqueues it when an input need is answered; Execute runs it here.
const cmdDeliverInput = "deliver_input"

// deliverInputPayload names the answered input need whose sealed value to deliver.
type deliverInputPayload struct {
	NeedID string `json:"need_id"`
}

// secretInputKinds are the input kinds request_input must never voice, whatever the
// agent asked for. They match the protected-data kinds the phone-sink policy forbids
// over an uncontrolled voice channel (no way to suppress a caller recording or DTMF
// capture): a one-time code, a password, a full card or account number, a government
// id. The protected-data capture plane, not request_input, is the channel for these.
var secretInputKinds = map[string]bool{
	"otp": true, "one_time_code": true, "one-time-code": true, "code": true,
	"password": true, "passcode": true, "pin": true,
	"ssn": true, "social_security": true, "gov_id": true, "government_id": true,
	"dob": true, "date_of_birth": true,
	"card": true, "card_number": true, "payment": true, "payment_instrument": true,
	"account_number": true, "bank_account": true,
}

// LiveInputDelivery turns an answered input need into what the live agent hears. It
// opens the sealed one-shot the principal supplied, refuses to voice a recognized
// secret kind, and reports the line to inject. The plaintext is cleared after use and
// never persisted, and the sealed store's delete-on-consume is the deliver-once
// arbiter, so a redelivery finds nothing rather than speaking twice.
type LiveInputDelivery struct {
	store  *storage.Store
	cipher *secrets.Cipher
}

// NewLiveInputDelivery binds the sealed-input store to the cipher that opens it.
func NewLiveInputDelivery(store *storage.Store, cipher *secrets.Cipher) *LiveInputDelivery {
	return &LiveInputDelivery{store: store, cipher: cipher}
}

// inputDecision is what to do with an answered input need at delivery: the line to
// speak, and whether a sealed value was read and so must be consumed afterward.
type inputDecision struct {
	say       string
	hadSealed bool
}

// Resolve opens an answered input need's sealed value and decides what the agent may
// hear. It is the first phase of the two-phase delivery: it reads without consuming,
// so a delivery that fails after this can retry. The caller consumes the sealed value
// (Consume) only once the injection is confirmed.
func (d *LiveInputDelivery) Resolve(ctx context.Context, need storage.OperationNeed) (inputDecision, error) {
	orgID, mode, ciphertext, ok, err := d.store.ReadOperationNeedInput(ctx, need.ID)
	if err != nil {
		return inputDecision{}, err
	}
	if !ok {
		// The need was answered without a value: the principal declined or had nothing
		// to give. Tell the agent so it stops waiting, with nothing to consume.
		return inputDecision{say: fmt.Sprintf("The answer to %s wasn't provided. Let the caller know you don't have it.", inputAbout(need))}, nil
	}
	if field, ok := inputField(need); ok && secretField(field) {
		// A recognized secret must not be spoken over voice. Consume it so it does not
		// linger, but disclose nothing.
		return refuseSecret, nil
	}
	plaintext, err := d.cipher.OpenFor(secrets.NeedInputPurpose(orgID, mode, need.ID), ciphertext)
	if err != nil {
		return inputDecision{}, fmt.Errorf("phonebind: open need input %s: %w", need.ID, err)
	}
	defer clear(plaintext)
	if containsCardNumber(plaintext) {
		// The field said it was something else, but the answer holds a card number.
		return refuseSecret, nil
	}
	return inputDecision{
		say:       fmt.Sprintf("Here is the answer to %s, which you may share with the caller: %s", inputAbout(need), plaintext),
		hadSealed: true,
	}, nil
}

// Consume deletes the sealed value once its delivery is confirmed, the second phase.
func (d *LiveInputDelivery) Consume(ctx context.Context, needID string) error {
	return d.store.DeleteOperationNeedInput(ctx, needID)
}

// inputAbout names the question an input need answers, quoted, so the agent knows
// which of its questions this is when several are out.
func inputAbout(need storage.OperationNeed) string {
	return quoted(need.Question, "the information you asked for")
}

// refuseSecret is the decision for a secret: say nothing of it, and consume it.
var refuseSecret = inputDecision{
	say:       "I have that, but it's not something I can read out on this call.",
	hadSealed: true,
}

// inputField is the single field an input need collects, read from the need's field
// schema. ok is false when the need carries no field schema.
func inputField(need storage.OperationNeed) (phone.InputField, bool) {
	if len(need.Fields) == 0 {
		return phone.InputField{}, false
	}
	var fields []phone.InputField
	if err := json.Unmarshal(need.Fields, &fields); err != nil || len(fields) == 0 {
		return phone.InputField{}, false
	}
	return fields[0], true
}

// secretWords are words that, in a field's name or label, mark it a secret.
var secretWords = map[string]bool{
	"password": true, "passcode": true, "passwd": true, "pin": true, "ssn": true,
	"otp": true, "cvv": true, "cvc": true, "2fa": true, "mfa": true, "passport": true,
	"dob": true, "card": true,
}

// cardRun finds a run of 13 to 19 digits, allowing one space, dot, hyphen or slash
// between them, the way people write a card number.
var cardRun = regexp.MustCompile(`\d(?:[ .\-/]?\d){12,18}`)

// containsCardNumber reports whether an answer holds a card number anywhere in it,
// not only as the whole answer: "Visa 4111 1111 1111 1111 exp 12/27" is still one.
func containsCardNumber(v []byte) bool {
	for _, run := range cardRun.FindAll(v, -1) {
		digits := bytes.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, run)
		if protecteddata.LooksLikeCardNumber(digits) {
			return true
		}
	}
	return false
}

// secretPhrases are multi-word names for a secret, matched in a field's normalized
// name or label.
var secretPhrases = []string{
	"one_time", "verification_code", "security_code", "auth_code", "authentication_code",
	"social_security", "card_number", "credit_card", "debit_card", "account_number",
	"routing_number", "bank_account", "date_of_birth", "birth_date", "government_id",
	"driver_license", "drivers_license", "tax_id",
}

// secretField reports whether an input field collects a secret. The voice model
// names, labels and classifies the field, so its kind alone can't be trusted: a
// password asked for as kind "text" is still a password. The kind is matched
// regardless of case and separators, and the name and label are read for the words
// and phrases that mark a secret.
func secretField(f phone.InputField) bool {
	if secretInputKinds[normalizeField(f.Kind)] {
		return true
	}
	for _, text := range []string{f.Name, f.Label} {
		norm := normalizeField(text)
		if norm == "" {
			continue
		}
		if norm == "code" {
			// A field that is only "code" is a one-time code; "zip code" and
			// "promo code" name what kind of code they are.
			return true
		}
		for _, word := range strings.Split(norm, "_") {
			if secretWords[word] {
				return true
			}
		}
		for _, phrase := range secretPhrases {
			if strings.Contains("_"+norm+"_", "_"+phrase+"_") {
				return true
			}
		}
	}
	return false
}

// normalizeField lowercases s and joins its words with underscores, so "Card
// Number", "card-number" and "card_number" all read as card_number.
func normalizeField(s string) string {
	words := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return strings.Join(words, "_")
}
