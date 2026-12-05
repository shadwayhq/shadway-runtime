package protecteddata

import (
	"fmt"
	"regexp"
)

// slotKeyPattern requires a slot key to be dotted, lower-case segments. A slot
// is the stable name for one value a subject holds. A subject can hold many
// account numbers and member ids, so a bare kind is not enough to address one.
// The slot ("health_insurance.aetna.member_id") is.
var slotKeyPattern = regexp.MustCompile(`^[a-z0-9_]+(\.[a-z0-9_]+)*$`)

// SlotKey is a validated slot key: the logical address of one value a subject
// holds. Values under a slot are immutable versions. The slot points at the
// current version, so superseding a value repoints the slot and every old
// version stays addressable for audit.
type SlotKey string

// ParseSlotKey validates a dotted slot key. It fails closed: an empty or
// malformed key returns an error. It never accepts a silent catch-all.
func ParseSlotKey(s string) (SlotKey, error) {
	if s == "" {
		return "", fmt.Errorf("protecteddata: empty slot key")
	}
	if len(s) > 128 {
		return "", fmt.Errorf("protecteddata: slot key %q exceeds 128 bytes", s)
	}
	if !slotKeyPattern.MatchString(s) {
		return "", fmt.Errorf("protecteddata: slot key %q is not dotted lower-case", s)
	}
	return SlotKey(s), nil
}

// String returns the raw key.
func (k SlotKey) String() string { return string(k) }

// aliasPattern requires a task-scoped alias to be a short, model-friendly token.
// An alias is the only handle the model ever sees. Inside the runtime it maps to
// a (slot, version) the model never learns.
var aliasPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Alias is the task-scoped name the model uses to refer to a protected value. It
// carries no org, subject, or version, so it is safe to put in a prompt and it
// means nothing outside the task that created it.
type Alias string

// ParseAlias validates a task-scoped alias.
func ParseAlias(s string) (Alias, error) {
	if !aliasPattern.MatchString(s) {
		return "", fmt.Errorf("protecteddata: alias %q is not a valid lower-case token", s)
	}
	return Alias(s), nil
}

// String returns the raw alias.
func (a Alias) String() string { return string(a) }
