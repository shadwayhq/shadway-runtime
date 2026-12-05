package phone

import (
	"fmt"
	"net/url"
	"strings"
)

// Number is the outbound identity a task calls from: the E.164 number and,
// reserved for a future per-agent voice configuration, an optional voice-agent
// reference. It is IDENTITY, not secret material — the Retell API key that
// authorizes the call lives in [shadway.Credentials].Secret (or the deployment
// key), never here.
//
// A provisioned phone-number resource yields exactly one of these; the app
// packs it into the task grant's credential ref with [PackNumber] and the
// channel unpacks it at execution with [parseNumber].
type Number struct {
	// E164 is the calling number ("+13025550123"). Required.
	E164 string
	// VoiceAgentRef is reserved for a per-assignment voice agent (v2); empty in
	// v1, where the deployment's default voice agent runs every call.
	VoiceAgentRef string
}

// refVersion tags the packed ref so its shape can evolve without silently
// misreading an old grant.
const refVersion = "phone:1"

// PackNumber encodes a [Number] as the opaque credential reference a task's
// Grant carries. Each field is percent-escaped and joined with '|':
// "phone:1|+13025550123|". The app's resolver stores and returns this verbatim;
// the channel unpacks it at execution.
func PackNumber(n Number) string {
	return strings.Join([]string{
		refVersion,
		url.QueryEscape(n.E164),
		url.QueryEscape(n.VoiceAgentRef),
	}, "|")
}

// ParseNumberE164 returns just the E.164 a credential ref packs — the app-side
// lookup that resolves a task's calling number back to its pool row. A malformed
// ref is a wiring bug, surfaced as an error.
func ParseNumberE164(ref string) (string, error) {
	n, err := parseNumber(ref)
	if err != nil {
		return "", err
	}
	return n.E164, nil
}

// parseNumber is PackNumber's inverse. A malformed ref is a wiring bug (the app
// composed a grant this provider never issued), reported as a Go error so it
// fails loudly rather than as a recorded rejection the planner would retry.
func parseNumber(ref string) (Number, error) {
	parts := strings.Split(ref, "|")
	if len(parts) != 3 || parts[0] != refVersion {
		return Number{}, fmt.Errorf("phone: malformed credential ref (want %q|e164|voice_agent)", refVersion)
	}
	e164, err := url.QueryUnescape(parts[1])
	if err != nil {
		return Number{}, fmt.Errorf("phone: malformed credential ref number: %w", err)
	}
	voiceAgent, err := url.QueryUnescape(parts[2])
	if err != nil {
		return Number{}, fmt.Errorf("phone: malformed credential ref voice agent: %w", err)
	}
	if e164 == "" {
		return Number{}, fmt.Errorf("phone: credential ref has no from number")
	}
	return Number{E164: e164, VoiceAgentRef: voiceAgent}, nil
}
