package threads

import (
	"context"
	"encoding/json"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// The audit actions a confirmed command is recorded under. They match the
// mandate endpoints', so the log reads the same whichever surface made the
// change.
var commandActions = map[string]string{
	"pause":         "mandate.paused",
	"resume":        "mandate.resumed",
	"cancel":        "mandate.cancelled",
	"configuration": "mandate.configured",
}

// execute applies the saved command through the mandate service.
func (s *Service) execute(ctx context.Context, p reqctx.Principal, cmd command) error {
	org, mode := p.OrgID, p.Mode
	if cmd.Kind == "configuration" {
		var params gen.MandateConfigurationParams
		if err := json.Unmarshal(cmd.Body, &params); err != nil {
			return err
		}
		_, err := s.deps.Mandates.UpdateConfiguration(ctx, org, mode, p.ActorID, cmd.MandateID, params)
		return err
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(cmd.Body, &body); err != nil {
		return err
	}
	var err error
	switch cmd.Kind {
	case "pause":
		_, err = s.deps.Mandates.PauseMandate(ctx, org, mode, cmd.MandateID, body.Reason)
	case "resume":
		_, err = s.deps.Mandates.ResumeMandate(ctx, org, mode, cmd.MandateID, body.Reason)
	case "cancel":
		_, err = s.deps.Mandates.CancelMandate(ctx, org, mode, cmd.MandateID, body.Reason)
	default:
		err = ErrInvalidState
	}
	return err
}

// reflects reports whether the mandate already shows the command's effect,
// which is how a retried confirm recognizes a change its first attempt made.
func (s *Service) reflects(ctx context.Context, p reqctx.Principal, cmd command) bool {
	m, err := s.deps.Mandates.Mandate(ctx, p.OrgID, p.Mode, cmd.MandateID)
	if err != nil {
		return false
	}
	switch cmd.Kind {
	case "pause":
		return m.Status == string(gen.MandateStatusPaused)
	case "cancel":
		return m.Status == string(gen.MandateStatusCanceled)
	case "resume":
		return m.Status == string(gen.MandateStatusCreated) || m.Status == string(gen.MandateStatusWorking)
	case "configuration":
		var params gen.MandateConfigurationParams
		return json.Unmarshal(cmd.Body, &params) == nil && int(m.ConfigVersion) > params.ExpectedConfigVersion
	}
	return false
}
