// Package ids mints the opaque, prefixed identifiers the public contract uses,
// like mnd_01K2GY... . The body after the prefix is Crockford base32 (the digits
// and uppercase letters with I, L, O, and U removed), so an id is URL-safe and
// hard to misread. Ids are generated from a cryptographically secure source.
package ids

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"strconv"
)

// crockford is the Crockford base32 alphabet, matching the contract's id pattern
// [0-9A-HJKMNP-TV-Z].
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// bodyLen is the number of Crockford characters after the prefix. The contract
// allows 20–32; 26 matches a ULID body and sits comfortably in range.
const bodyLen = 26

// New returns a fresh identifier with the given prefix, e.g. New("mnd") ->
// "mnd_01K2GY...". It panics only if the system's secure random source fails,
// which a running service cannot sensibly continue past.
func New(prefix string) string {
	buf := make([]byte, bodyLen)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("ids: secure random source failed: %v", err))
	}
	for i, b := range buf {
		buf[i] = crockford[int(b)%len(crockford)]
	}
	return prefix + "_" + string(buf)
}

// Derived returns the identifier a durable step must use for the index-th row
// it writes under operationID. The id is a pure function of its inputs, so a
// replayed step computes the same id, finds the row it already wrote, and
// does not create a second one. The body is the first 26 Crockford characters
// of sha256(operationID + "|" + index), which the contract's id pattern accepts.
func Derived(prefix, operationID string, index int) string {
	sum := sha256.Sum256([]byte(operationID + "|" + strconv.Itoa(index)))
	buf := make([]byte, bodyLen)
	for i := range buf {
		buf[i] = crockford[int(sum[i])%len(crockford)]
	}
	return prefix + "_" + string(buf)
}
