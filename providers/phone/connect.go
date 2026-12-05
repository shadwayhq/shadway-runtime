package phone

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// NumberImport describes a supplier-owned number to import into Retell. The
// termination URI and SIP auth identify the SIP trunk the number lives
// on; InboundWebhookURL points inbound calls at Shadway's synchronous decision
// hook. A number is imported with no agents bound — binding is a later, explicit
// assignment step — so an imported-but-unassigned number answers no call.
type NumberImport struct {
	E164              string
	TerminationURI    string
	SIPUsername       string
	SIPPassword       string
	InboundWebhookURL string
	Nickname          string
}

// NumberResource is the Retell-side result of importing a number: the identity
// the app packs into a task grant once the number is assigned.
type NumberResource struct {
	E164 string
}

// ImportNumber imports a supplier-owned number into Retell with no agents bound.
func (p *Provider) ImportNumber(ctx context.Context, spec NumberImport) (NumberResource, error) {
	if _, err := p.client.ImportNumber(ctx, retell.ImportNumberRequest{
		PhoneNumber:          spec.E164,
		TerminationURI:       spec.TerminationURI,
		SIPTrunkAuthUsername: spec.SIPUsername,
		SIPTrunkAuthPassword: spec.SIPPassword,
		InboundWebhookURL:    spec.InboundWebhookURL,
		Nickname:             spec.Nickname,
	}); err != nil {
		return NumberResource{}, err
	}
	return NumberResource{E164: spec.E164}, nil
}

// BindAgents binds the deployment's voice agent as the OUTBOUND agent on a
// number, leaving inbound agents empty. Leaving inbound unbound is deliberate:
// an inbound call must fail closed to Shadway's synchronous decision hook rather
// than fall back to a generic agent when Shadway is unavailable. agentVersion of
// 0 leaves the version unpinned.
func (p *Provider) BindAgents(ctx context.Context, e164, agentID string, agentVersion int) error {
	req := retell.UpdateNumberRequest{
		InboundAgents:  []retell.AgentWeight{},
		OutboundAgents: []retell.AgentWeight{{AgentID: agentID, Weight: 1}},
	}
	if agentVersion > 0 {
		v := agentVersion
		req.OutboundAgents[0].AgentVersion = &v
	}
	_, err := p.client.UpdateNumber(ctx, e164, req)
	return err
}

// DetachAgents unbinds all agents from a number, so a pooled number answers no
// call and places none.
func (p *Provider) DetachAgents(ctx context.Context, e164 string) error {
	_, err := p.client.UpdateNumber(ctx, e164, retell.UpdateNumberRequest{
		InboundAgents:  []retell.AgentWeight{},
		OutboundAgents: []retell.AgentWeight{},
	})
	return err
}

// NumberBinding reports the agents Retell currently has bound to a number — the
// verification the converger reads before declaring a capability ready.
type NumberBinding struct {
	E164          string
	OutboundAgent string
}

// GetNumber reads a number's current binding from Retell.
func (p *Provider) GetNumber(ctx context.Context, e164 string) (NumberBinding, error) {
	num, err := p.client.GetNumber(ctx, e164)
	if err != nil {
		return NumberBinding{}, err
	}
	b := NumberBinding{E164: num.PhoneNumber}
	if len(num.OutboundAgents) > 0 {
		b.OutboundAgent = num.OutboundAgents[0].AgentID
	}
	return b, nil
}

// RemoveNumber deletes a number from Retell (it stays owned in our supplier
// account). Idempotent: an already-removed number reports success.
func (p *Provider) RemoveNumber(ctx context.Context, e164 string) error {
	return p.client.DeleteNumber(ctx, e164)
}
