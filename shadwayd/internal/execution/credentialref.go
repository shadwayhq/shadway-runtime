// Package execution is the production capability executor: the effect-intent
// state machine that turns an authorized gateway decision into a metered, exactly-
// once provider effect, and the credential resolver that opens a task's pinned
// managed resource just in time. It replaces the worker's fail-closed stand-in.
//
// The executor wraps the SDK channel proxy. The proxy owns the security order of
// operations (Allow interlock, vocabulary, credential resolution, channel,
// reconcile); this package owns everything the proxy cannot see: entitlement
// admission before the durable claim, usage metering, and the intent record that
// makes a crashed effect safe to retry.
package execution

import (
	"fmt"
	"strings"
)

// credRefVersion is the scheme version carried in a credential ref, so the format
// can evolve without a resolver silently misreading an old handle as a new one.
const credRefVersion = "1"

// credentialRef is the parsed managed-resource credential handle. It names the
// tenant scope and mandate the credential belongs to alongside the resource id,
// so the executor can prove the handle it was given matches the scope it derived
// server-side — the ref is a lookup key, never authority on its own.
type credentialRef struct {
	OrgID      string
	Mode       string
	MandateID  string
	ResourceID string
}

// BuildCredentialRef renders the handle LoadTask stamps onto a grant. The proxy
// carries it verbatim to the resolver, and the executor re-derives the same scope
// from the operation id to check it. Format: mrc:<version>:<org>:<mode>:<mandate>:<resource>.
// Every segment is a colon-free opaque id (or the mode literal), so the fixed
// six-field split is unambiguous.
func BuildCredentialRef(orgID, mode, mandateID, resourceID string) string {
	return strings.Join([]string{"mrc", credRefVersion, orgID, mode, mandateID, resourceID}, ":")
}

// parseCredentialRef splits a handle back into its scope. A malformed ref is a
// wiring bug — LoadTask is the only writer — so it is a hard error, never a
// recorded result.
func parseCredentialRef(ref string) (credentialRef, error) {
	parts := strings.Split(ref, ":")
	if len(parts) != 6 || parts[0] != "mrc" || parts[1] != credRefVersion {
		return credentialRef{}, fmt.Errorf("execution: malformed credential ref %q", ref)
	}
	return credentialRef{OrgID: parts[2], Mode: parts[3], MandateID: parts[4], ResourceID: parts[5]}, nil
}

// ResourceOfRef names the tenant and managed resource a credential ref points
// at, for components that describe the resource (its address) without opening
// its credential.
func ResourceOfRef(ref string) (orgID, mode, resourceID string, err error) {
	cr, err := parseCredentialRef(ref)
	if err != nil {
		return "", "", "", err
	}
	return cr.OrgID, cr.Mode, cr.ResourceID, nil
}
