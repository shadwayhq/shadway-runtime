package emailbind

import "context"

// SendOwnershipLink uses platform acquisition funding, never a mandate's send.
func (b *Binding) SendOwnershipLink(ctx context.Context, destination, link, id string) error {
	return b.provider.SendOwnershipLink(ctx, destination, link, id)
}
