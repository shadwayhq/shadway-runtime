// Package amendmentview projects stored mandate amendments into the public API
// shape. It is shared by handlers and event producers so both surfaces serialize
// the same authority replacement.
package amendmentview

import (
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Project converts one stored amendment to its contract representation.
func Project(amendment storage.Amendment) (gen.MandateAmendment, error) {
	var previous gen.Authority
	if err := json.Unmarshal(amendment.PreviousAuthority, &previous); err != nil {
		return gen.MandateAmendment{}, fmt.Errorf(
			"amendmentview: decode previous authority for %s: %w",
			amendment.ID,
			err,
		)
	}
	var authority gen.Authority
	if err := json.Unmarshal(amendment.Authority, &authority); err != nil {
		return gen.MandateAmendment{}, fmt.Errorf(
			"amendmentview: decode authority for %s: %w",
			amendment.ID,
			err,
		)
	}
	return gen.MandateAmendment{
		Id:                amendment.ID,
		Object:            gen.MandateAmendmentObjectMandateAmendment,
		Mandate:           amendment.MandateID,
		Version:           int(amendment.Version),
		PreviousAuthority: previous,
		Authority:         authority,
		AuthorizedBy:      amendment.AuthorizedBy,
		Reason:            amendment.Reason,
		EffectiveAt:       amendment.EffectiveAt,
		Livemode:          amendment.Mode == "live",
	}, nil
}
