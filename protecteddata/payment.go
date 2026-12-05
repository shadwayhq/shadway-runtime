package protecteddata

import (
	"regexp"
	"strconv"
	"time"
)

// Allowance is the purchase a payment disclosure is bound to. It is the
// Agentic Commerce Protocol's Allowance object, field for field, from the
// Delegate Payment specification (spec version 2026-04-17). Shadway does not
// define its own shape here on purpose: a payment credential handed to an agent
// is only as safe as the constraints the receiving PSP enforces, and those
// constraints have to be expressed in the vocabulary the PSP already validates.
//
// Shadway sits on the agent side of that specification, never the PSP side. The
// PSP side of delegate_payment accepts a raw card number and is inside PCI DSS
// scope; the agent side holds a PSP-issued instrument reference, asks its PSP to
// mint a vault token scoped by this allowance, and forwards only that token. So
// Shadway never stores, receives, or transmits a PAN or CVC, and the allowance
// is the whole of what it asserts about the purchase.
//
// The allowance is also what makes a payment approval legible. Without it an
// approval reads "disclose your card to this host", which a person cannot
// meaningfully judge. With it the approval reads "pay up to $48.20 at
// acme_corp", which is the decision they were actually being asked to make.
type Allowance struct {
	// Reason is the usage pattern. The specification currently defines exactly
	// one value, one_time, meaning the credential must not be reused for another
	// flow. Shadway rejects anything else rather than guessing at a future value.
	Reason AllowanceReason `json:"reason"`
	// MaxAmount is the ceiling the credential may be charged, in the currency's
	// minor units (4820 is $48.20; 100 is ¥100). Minor units are the
	// specification's unit and avoid a float ever touching a payment amount.
	MaxAmount int64 `json:"max_amount"`
	// Currency is a lowercase ISO-4217 code.
	Currency string `json:"currency"`
	// CheckoutSessionID references the checkout this payment settles. It is what
	// stops an authorization for one cart being replayed against another.
	CheckoutSessionID string `json:"checkout_session_id"`
	// MerchantID identifies the merchant permitted to use the token.
	MerchantID string `json:"merchant_id"`
	// ExpiresAt is when the allowance stops being usable.
	ExpiresAt time.Time `json:"expires_at"`
}

// AllowanceReason is the closed set of allowance usage patterns.
type AllowanceReason string

// AllowanceReasonOneTime is the only reason the specification defines: the
// credential is good for this checkout and must not be presented again.
const AllowanceReasonOneTime AllowanceReason = "one_time"

// maxMerchantIDLen and maxCheckoutSessionIDLen bound the two free-text
// identifiers. The specification caps merchant_id at 256; the same bound is
// applied to the session id so neither can be used to smuggle a payload through
// an audit surface that renders them.
const (
	maxMerchantIDLen        = 256
	maxCheckoutSessionIDLen = 256
)

var currencyPattern = regexp.MustCompile(`^[a-z]{3}$`)

// Validate reports whether the allowance is well formed per the Delegate Payment
// specification. It is checked before authorization rather than at the PSP call,
// so a malformed allowance cannot reach a person as an approval prompt that
// misstates what they are agreeing to pay.
func (a Allowance) Validate() error {
	if a.Reason != AllowanceReasonOneTime {
		return &InvalidError{What: "allowance reason", Value: string(a.Reason)}
	}
	if a.MaxAmount <= 0 {
		return &InvalidError{What: "allowance max_amount", Value: strconv.FormatInt(a.MaxAmount, 10)}
	}
	if !currencyPattern.MatchString(a.Currency) {
		return &InvalidError{What: "allowance currency", Value: a.Currency}
	}
	if n := len(a.CheckoutSessionID); n == 0 || n > maxCheckoutSessionIDLen {
		return &InvalidError{What: "allowance checkout_session_id", Value: a.CheckoutSessionID}
	}
	if n := len(a.MerchantID); n == 0 || n > maxMerchantIDLen {
		return &InvalidError{What: "allowance merchant_id", Value: a.MerchantID}
	}
	if a.ExpiresAt.IsZero() {
		return &InvalidError{What: "allowance expires_at", Value: ""}
	}
	return nil
}

// Expired reports whether the allowance has aged out as of now. The broker
// checks it at authorization and again at materialization, because an approval
// can sit for hours between the two and a stale allowance must not settle.
func (a Allowance) Expired(now time.Time) bool { return !now.Before(a.ExpiresAt) }

// Within reports whether this allowance stays inside the cap a standing consent
// rule granted. A rule permits spending up to some ceiling at some merchant; a
// specific purchase may use that rule only if it charges the same currency, the
// same merchant, and no more than the ceiling. Anything else needs its own
// approval.
func (a Allowance) Within(granted Allowance) bool {
	return a.Currency == granted.Currency &&
		a.MerchantID == granted.MerchantID &&
		a.MaxAmount <= granted.MaxAmount
}

// A primary account number is 12 to 19 digits across the card networks.
const (
	minPANDigits = 12
	maxPANDigits = 19
)

// LooksLikeCardNumber reports whether v could be a primary account number: 12 to
// 19 digits once spaces and dashes are dropped, passing the Luhn check.
//
// It exists to keep Shadway structurally outside PCI DSS scope. A payment
// instrument in Shadway is a reference to a credential the PSP holds, never the
// credential itself, and the capture path refuses anything card-shaped rather
// than trusting callers to send the right thing. Under the PCI SSC tokenization
// guidance a system stays out of the cardholder data environment only while it
// cannot store, process, or transmit a PAN, so this refusal is a scope boundary,
// not a validation nicety.
//
// It takes bytes and returns only a boolean: the caller must never log, echo, or
// report the value it rejected.
func LooksLikeCardNumber(v []byte) bool {
	digits := make([]byte, 0, len(v))
	for _, c := range v {
		switch {
		case c >= '0' && c <= '9':
			digits = append(digits, c-'0')
		case c == ' ' || c == '-':
		default:
			return false
		}
	}
	if len(digits) < minPANDigits || len(digits) > maxPANDigits {
		return false
	}
	return luhn(digits)
}

// luhn reports whether the digit sequence satisfies the Luhn checksum.
func luhn(digits []byte) bool {
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i])
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
