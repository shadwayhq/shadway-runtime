package shadway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"
)

// DelegationGrant is one signed link in an attenuated authority chain. Every
// child may only remove capabilities, add prohibitions, lower spend, shorten
// expiry, and name a new subject. It can never mint authority its parent lacked.
type DelegationGrant struct {
	ID             string    `json:"id"`
	MandateID      string    `json:"mandate_id"`
	MandateVersion int       `json:"mandate_version"`
	ParentHash     string    `json:"parent_hash,omitempty"`
	Issuer         string    `json:"issuer"`
	Subject        string    `json:"subject"`
	Capabilities   []string  `json:"capabilities,omitempty"`
	Prohibitions   []string  `json:"prohibitions,omitempty"`
	MaxSpendMinor  int64     `json:"max_spend_minor"`
	ExpiresAt      time.Time `json:"expires_at"`
	Depth          int       `json:"depth"`
	KeyID          string    `json:"key_id,omitempty"`
	Signature      []byte    `json:"signature,omitempty"`
}

// DelegationChain is ordered root-first. It is safe to forward to a provider;
// it contains policy and signatures, never credentials.
type DelegationChain []DelegationGrant

// DelegationConstraints are the only choices an attenuating delegate makes.
type DelegationConstraints struct {
	ID            string
	Subject       string
	Capabilities  []string
	Prohibitions  []string
	MaxSpendMinor int64
	ExpiresAt     time.Time
}

// IssueDelegation creates a root grant tied to an already-signed mandate.
func IssueDelegation(m Mandate, subject string, signer Signer) (DelegationChain, error) {
	if len(m.Signature) == 0 {
		return nil, fmt.Errorf("delegation: mandate is unsigned")
	}
	if subject == "" {
		return nil, fmt.Errorf("delegation: subject is required")
	}
	g := DelegationGrant{
		ID: fmt.Sprintf("%s:%d:0", m.ID, m.Version), MandateID: m.ID, MandateVersion: m.Version,
		Issuer: m.Principal, Subject: subject, Capabilities: sortedUnique(m.Capabilities),
		Prohibitions: sortedUnique(m.Prohibitions), MaxSpendMinor: m.Limits.MaxSpendMinor,
		ExpiresAt: m.ExpiresAt.UTC(), Depth: 0,
	}
	signed, err := signDelegation(g, signer)
	if err != nil {
		return nil, err
	}
	return DelegationChain{signed}, nil
}

// Attenuate appends a strictly non-widening signed grant.
func (c DelegationChain) Attenuate(next DelegationConstraints, signer Signer) (DelegationChain, error) {
	if len(c) == 0 {
		return nil, fmt.Errorf("delegation: empty parent chain")
	}
	parent := c[len(c)-1]
	if err := verifyDelegationSignature(parent, signer); err != nil {
		return nil, err
	}
	g := DelegationGrant{
		ID: next.ID, MandateID: parent.MandateID, MandateVersion: parent.MandateVersion,
		ParentHash: delegationHash(parent), Issuer: parent.Subject, Subject: next.Subject,
		Capabilities: sortedUnique(next.Capabilities), Prohibitions: sortedUnique(next.Prohibitions),
		MaxSpendMinor: next.MaxSpendMinor, ExpiresAt: next.ExpiresAt.UTC(), Depth: parent.Depth + 1,
	}
	if g.ID == "" || g.Subject == "" {
		return nil, fmt.Errorf("delegation: id and subject are required")
	}
	if err := validateAttenuation(parent, g); err != nil {
		return nil, err
	}
	signed, err := signDelegation(g, signer)
	if err != nil {
		return nil, err
	}
	out := append(DelegationChain(nil), c...)
	return append(out, signed), nil
}

// VerifyDelegation verifies the mandate, every signature/link, and every
// attenuation rule. It is the provider-side trust gate before autonomous work.
func VerifyDelegation(m Mandate, c DelegationChain, verifier Signer) error {
	if err := m.Verify(verifier); err != nil {
		return fmt.Errorf("delegation: mandate: %w", err)
	}
	if len(c) == 0 {
		return fmt.Errorf("delegation: empty chain")
	}
	root := c[0]
	if root.MandateID != m.ID || root.MandateVersion != m.Version || root.Issuer != m.Principal ||
		!slices.Equal(root.Capabilities, sortedUnique(m.Capabilities)) ||
		!slices.Equal(root.Prohibitions, sortedUnique(m.Prohibitions)) ||
		root.MaxSpendMinor != m.Limits.MaxSpendMinor || !root.ExpiresAt.Equal(m.ExpiresAt.UTC()) || root.Depth != 0 || root.ParentHash != "" {
		return fmt.Errorf("delegation: root does not match mandate")
	}
	for i := range c {
		if err := verifyDelegationSignature(c[i], verifier); err != nil {
			return fmt.Errorf("delegation: link %d: %w", i, err)
		}
		if i > 0 {
			if c[i].ParentHash != delegationHash(c[i-1]) {
				return fmt.Errorf("delegation: link %d parent hash mismatch", i)
			}
			if err := validateAttenuation(c[i-1], c[i]); err != nil {
				return fmt.Errorf("delegation: link %d: %w", i, err)
			}
		}
	}
	return nil
}

func signDelegation(g DelegationGrant, signer Signer) (DelegationGrant, error) {
	payload, err := delegationSigningBytes(g)
	if err != nil {
		return DelegationGrant{}, err
	}
	sig, keyID, err := signer.Sign(payload)
	if err != nil {
		return DelegationGrant{}, fmt.Errorf("delegation: sign: %w", err)
	}
	g.Signature, g.KeyID = sig, keyID
	return g, nil
}

func verifyDelegationSignature(g DelegationGrant, verifier Signer) error {
	if len(g.Signature) == 0 {
		return fmt.Errorf("unsigned grant")
	}
	payload, err := delegationSigningBytes(g)
	if err != nil {
		return err
	}
	if err := verifier.Verify(payload, g.Signature, g.KeyID); err != nil {
		return fmt.Errorf("invalid signature: %w", err)
	}
	return nil
}

func delegationSigningBytes(g DelegationGrant) ([]byte, error) {
	g.Signature, g.KeyID = nil, ""
	g.Capabilities, g.Prohibitions = sortedUnique(g.Capabilities), sortedUnique(g.Prohibitions)
	return json.Marshal(g)
}

func delegationHash(g DelegationGrant) string {
	raw, _ := json.Marshal(g)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func validateAttenuation(parent, child DelegationGrant) error {
	if child.MandateID != parent.MandateID || child.MandateVersion != parent.MandateVersion ||
		child.Issuer != parent.Subject || child.Depth != parent.Depth+1 {
		return fmt.Errorf("invalid lineage")
	}
	if !subset(child.Capabilities, parent.Capabilities) {
		return fmt.Errorf("capabilities widen parent")
	}
	if !subset(parent.Prohibitions, child.Prohibitions) {
		return fmt.Errorf("prohibitions remove a parent restriction")
	}
	if child.MaxSpendMinor < 0 || (parent.MaxSpendMinor == 0 && child.MaxSpendMinor != 0) ||
		(parent.MaxSpendMinor > 0 && child.MaxSpendMinor > parent.MaxSpendMinor) {
		return fmt.Errorf("spend widens parent")
	}
	if child.ExpiresAt.IsZero() || child.ExpiresAt.After(parent.ExpiresAt) {
		return fmt.Errorf("expiry widens parent")
	}
	return nil
}

func subset(values, allowed []string) bool {
	for _, value := range values {
		if !slices.Contains(allowed, value) {
			return false
		}
	}
	return true
}

func sortedUnique(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return slices.Compact(out)
}
