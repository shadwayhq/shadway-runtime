package email

import (
	"fmt"
	"net/url"
	"strings"
)

// Sender is the outbound identity a task sends as: the address, an optional
// display name, and the Resend domain the address belongs to. It is IDENTITY,
// not secret material — the Resend API key that authorizes the send lives in
// [shadway.Credentials].Secret (or the deployment's platform key), never here.
//
// A provisioned sender resource yields exactly one of these; the app packs it
// into the task grant's credential ref with [PackSender] and the channel
// unpacks it at execution with [parseSender].
type Sender struct {
	// FromAddress is the envelope-from address ("agent@acme.com"). Required.
	FromAddress string
	// FromName is the optional display name ("Acme Support"). Empty sends the
	// bare address.
	FromName string
	// DomainID is the Resend domain resource the address belongs to, retained so
	// reconciliation and release can reach the domain without a name lookup.
	DomainID string
}

// From renders the sender for Resend's "from" field: `"Name <addr>"` when a
// display name is set, otherwise the bare address.
func (s Sender) From() string {
	if s.FromName == "" {
		return s.FromAddress
	}
	return s.FromName + " <" + s.FromAddress + ">"
}

// PackSender encodes a [Sender] as the opaque credential reference a task's
// Grant carries. Each field is percent-escaped and joined with '|', so a
// display name may contain any character without ambiguating the ref:
// "email:1|Acme%20Support|agent%40acme.com|dom_123". The app's resolver stores
// and returns this verbatim; the channel unpacks it at execution.
func PackSender(s Sender) string {
	return strings.Join([]string{
		refVersion,
		url.QueryEscape(s.FromName),
		url.QueryEscape(s.FromAddress),
		url.QueryEscape(s.DomainID),
	}, "|")
}

// refVersion tags the packed ref so its shape can evolve without silently
// misreading an old grant.
const refVersion = "email:1"

// parseSender is PackSender's inverse. A malformed ref is a wiring bug (the app
// composed a grant this provider never issued), reported as a Go error so it
// fails loudly rather than as a recorded rejection the planner would retry.
func parseSender(ref string) (Sender, error) {
	parts := strings.Split(ref, "|")
	if len(parts) != 4 || parts[0] != refVersion {
		return Sender{}, fmt.Errorf("email: malformed credential ref (want %q|name|address|domain)", refVersion)
	}
	name, err := url.QueryUnescape(parts[1])
	if err != nil {
		return Sender{}, fmt.Errorf("email: malformed credential ref name: %w", err)
	}
	addr, err := url.QueryUnescape(parts[2])
	if err != nil {
		return Sender{}, fmt.Errorf("email: malformed credential ref address: %w", err)
	}
	domain, err := url.QueryUnescape(parts[3])
	if err != nil {
		return Sender{}, fmt.Errorf("email: malformed credential ref domain: %w", err)
	}
	if addr == "" {
		return Sender{}, fmt.Errorf("email: credential ref has no from address")
	}
	return Sender{FromAddress: addr, FromName: name, DomainID: domain}, nil
}
