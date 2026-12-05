package phonebind

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// testCipher builds a cipher over a fixed 32-byte key for a delivery test.
func testCipher(t *testing.T) *secrets.Cipher {
	t.Helper()
	c, err := secrets.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	return c
}

// answerInputNeed opens an input need of the given kind, seals value under the need's
// purpose, and answers it, driving the phone driver's OnNeedAnswered so the delivery
// command is enqueued. It returns the need id.
func (f *opDriverFixture) answerInputNeed(t *testing.T, cipher *secrets.Cipher, kind, value string) string {
	t.Helper()
	return f.answerInputField(t, cipher, phone.InputField{Name: "policy_number", Kind: kind}, value)
}

// answerInputField is answerInputNeed for a field the test names and labels itself.
func (f *opDriverFixture) answerInputField(t *testing.T, cipher *secrets.Cipher, field phone.InputField, value string) string {
	t.Helper()
	ctx := context.Background()
	fields, err := phone.EncodeInputFields(field)
	if err != nil {
		t.Fatalf("encode fields: %v", err)
	}
	need, err := f.store.RaiseInvocationNeed(ctx, storage.InvocationNeed{
		OperationID: f.opID, Kind: storage.NeedInput, Question: "What is your policy number?", Fields: fields,
	})
	if err != nil {
		t.Fatalf("raise input need: %v", err)
	}
	org := f.op(t).OrgID
	sealed, err := cipher.SealFor(secrets.NeedInputPurpose(org, "test", need.ID), []byte(value))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if err := f.svc.AnswerNeed(ctx, need.ID, operation.NeedAnswer{Approve: true, InputCiphertext: sealed}); err != nil {
		t.Fatalf("answer need: %v", err)
	}
	return need.ID
}

// TestInputDeliveryInjectsPlainValue proves an answered plain input need's value is
// opened and injected into the live call, and the sealed one-shot is consumed.
func TestInputDeliveryInjectsPlainValue(t *testing.T) {
	f := newOpDriverFixture(t)
	cipher := testCipher(t)
	f.driver.SetInputDelivery(NewLiveInputDelivery(f.store, cipher))

	needID := f.answerInputNeed(t, cipher, "text", "PN-4417")
	f.runCommands(t)

	pushed := f.control.pushed(f.callID)
	if len(pushed) != 1 {
		t.Fatalf("pushed %d updates, want 1", len(pushed))
	}
	if !strings.Contains(pushed[0].AdditionalContext, "PN-4417") {
		t.Fatalf("injected context %q omits the value", pushed[0].AdditionalContext)
	}
	if !pushed[0].TriggerResponse {
		t.Fatal("input delivery must trigger the agent to respond")
	}
	if has, _ := f.store.HasOperationNeedInput(context.Background(), needID); has {
		t.Fatal("sealed input still present after delivery, want consumed")
	}
}

// TestInputDeliveryRefusesSecretKind proves an answered input classified as a secret
// (a one-time code) is never voiced, and is still consumed so it does not linger.
func TestInputDeliveryRefusesSecretKind(t *testing.T) {
	f := newOpDriverFixture(t)
	cipher := testCipher(t)
	f.driver.SetInputDelivery(NewLiveInputDelivery(f.store, cipher))

	needID := f.answerInputNeed(t, cipher, "otp", "483920")
	f.runCommands(t)

	pushed := f.control.pushed(f.callID)
	if len(pushed) != 1 {
		t.Fatalf("pushed %d updates, want 1", len(pushed))
	}
	if strings.Contains(pushed[0].AdditionalContext, "483920") {
		t.Fatalf("secret value was voiced: %q", pushed[0].AdditionalContext)
	}
	if has, _ := f.store.HasOperationNeedInput(context.Background(), needID); has {
		t.Fatal("sealed secret still present after refusal, want consumed")
	}
}

// TestInputDeliveryRefusesMislabelledSecret proves the voice model's choice of kind
// can't unlock a secret: the field's name and label are read too, and a value shaped
// like a card number is refused whatever the field says it is.
func TestInputDeliveryRefusesMislabelledSecret(t *testing.T) {
	cases := []struct {
		name  string
		field phone.InputField
		value string
	}{
		{name: "password named, text kind", field: phone.InputField{Name: "password", Kind: "text"}, value: "hunter2-SECRET"},
		{name: "kind in another case", field: phone.InputField{Name: "value", Kind: "Password"}, value: "hunter2-SECRET"},
		{name: "pin in the label", field: phone.InputField{Name: "value", Label: "Your account PIN", Kind: "text"}, value: "4471"},
		{name: "card number as text", field: phone.InputField{Name: "reference", Kind: "text"}, value: "4111 1111 1111 1111"},
		{name: "card number in a sentence", field: phone.InputField{Name: "details", Kind: "text"}, value: "Visa 4111 1111 1111 1111 exp 12/27"},
		{name: "card number with dots", field: phone.InputField{Name: "details", Kind: "text"}, value: "4111.1111.1111.1111"},
		{name: "date of birth named DOB", field: phone.InputField{Name: "DOB", Kind: "text"}, value: "1990-04-12"},
		{name: "card in the label", field: phone.InputField{Name: "value", Label: "Card", Kind: "text"}, value: "5555 5555 5555 4444 SECRET"},
		{name: "a bare code", field: phone.InputField{Name: "code", Kind: "text"}, value: "483920"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpDriverFixture(t)
			cipher := testCipher(t)
			f.driver.SetInputDelivery(NewLiveInputDelivery(f.store, cipher))

			needID := f.answerInputField(t, cipher, tc.field, tc.value)
			f.runCommands(t)

			pushed := f.control.pushed(f.callID)
			if len(pushed) != 1 {
				t.Fatalf("pushed %d updates, want 1", len(pushed))
			}
			if strings.Contains(pushed[0].AdditionalContext, tc.value) {
				t.Fatalf("secret value was voiced: %q", pushed[0].AdditionalContext)
			}
			if has, _ := f.store.HasOperationNeedInput(context.Background(), needID); has {
				t.Fatal("sealed secret still present after refusal, want consumed")
			}
		})
	}
}

// Ordinary fields whose names hold a word like "code" are still voiced.
func TestSecretFieldLeavesOrdinaryFields(t *testing.T) {
	for _, f := range []phone.InputField{
		{Name: "zip_code", Kind: "text"},
		{Name: "promo code", Label: "Promo code", Kind: "text"},
		{Name: "preferred_time", Label: "Preferred time", Kind: "text"},
		{Name: "policy_number", Kind: "text"},
		{Name: "postcode", Label: "Postal code", Kind: "text"},
	} {
		if secretField(f) {
			t.Fatalf("%+v classified as a secret", f)
		}
	}
}

// TestInputDeliveryNamesTheQuestion proves an answer the principal typed reaches the
// call naming the question it answers.
func TestInputDeliveryNamesTheQuestion(t *testing.T) {
	f := newOpDriverFixture(t)
	cipher := testCipher(t)
	f.driver.SetInputDelivery(NewLiveInputDelivery(f.store, cipher))

	f.answerInputNeed(t, cipher, "text", "PN-4417")
	f.runCommands(t)

	pushed := f.control.pushed(f.callID)
	if len(pushed) != 1 || !strings.Contains(pushed[0].AdditionalContext, `"What is your policy number?"`) {
		t.Fatalf("pushed = %+v, want the answer to name its question", pushed)
	}
}

// Ordinary answers with digits in them are still voiced: a phone number, and a
// 16-digit order number that isn't a card number.
func TestContainsCardNumberLeavesOrdinaryDigits(t *testing.T) {
	for _, v := range []string{"+1 (617) 555-0134", "Order 1234 5678 9012 3456", "PN-4417", "Thursday at 2"} {
		if containsCardNumber([]byte(v)) {
			t.Fatalf("%q read as a card number", v)
		}
	}
	if !containsCardNumber([]byte("card is 4111-1111-1111-1111, thanks")) {
		t.Fatal("a card number inside a sentence was not found")
	}
}
