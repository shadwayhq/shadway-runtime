package runtimeadapt

import (
	"context"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
)

type AuthorityIssuer struct{ signer shadway.Signer }

var _ agent.AuthorityIssuer = (*AuthorityIssuer)(nil)

func NewAuthorityIssuer(signer shadway.Signer) *AuthorityIssuer {
	return &AuthorityIssuer{signer: signer}
}

func (i *AuthorityIssuer) Issue(_ context.Context, task agent.Task, action shadway.Action) (shadway.Authority, error) {
	chain, err := shadway.IssueDelegation(task.Mandate, action.Capability(), i.signer)
	if err != nil {
		return shadway.Authority{}, err
	}
	return shadway.Authority{
		Prohibitions: task.Mandate.Prohibitions, MaxSpendMinor: task.Mandate.Limits.MaxSpendMinor,
		Delegation: chain,
	}, nil
}
