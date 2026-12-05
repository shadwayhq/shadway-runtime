package handlers

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListActions lists the workspace's own actions for the Actions page.
func (s *Server) ListActions(ctx context.Context, req gen.ListActionsRequestObject) (gen.ListActionsResponseObject, error) {
	p, err := s.recipePrincipal(ctx, nil)
	if err != nil {
		return nil, err
	}
	page, err := s.recipes.Actions(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, recipeError(err)
	}
	data := make([]gen.Action, len(page.Actions))
	for i, a := range page.Actions {
		data[i] = actionView(a, p.Mode, "")
	}
	return gen.ListActions200JSONResponse{ActionListResponseJSONResponse: gen.ActionListResponseJSONResponse{
		Body: gen.ActionList{Object: gen.ActionListObjectList, Data: data, HasMore: page.Next != "", NextCursor: nextCursor(page.Next)},
	}}, nil
}

// GetAction reads one action with the jobs that ran it and its changes.
func (s *Server) GetAction(ctx context.Context, req gen.GetActionRequestObject) (gen.GetActionResponseObject, error) {
	p, err := s.recipePrincipal(ctx, nil)
	if err != nil {
		return nil, err
	}
	a, err := s.recipes.Action(ctx, p.OrgID, p.Mode, req.CapabilityId)
	if err != nil {
		return nil, recipeError(err)
	}
	return gen.GetAction200JSONResponse{ActionResponseJSONResponse: gen.ActionResponseJSONResponse{
		Body: actionView(a, p.Mode, p.ActorID),
	}}, nil
}

// CreateActionMake asks Shadway to make a new action as the person
// describes it.
func (s *Server) CreateActionMake(ctx context.Context, req gen.CreateActionMakeRequestObject) (gen.CreateActionMakeResponseObject, error) {
	p, err := s.recipePrincipal(ctx, requirePublisher)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	c, err := s.recipes.RequestMake(ctx, p.OrgID, p.Mode, p.ActorID, req.Body.Message)
	if err != nil {
		return nil, recipeError(err)
	}
	return gen.CreateActionMake202JSONResponse{ActionMakeResponseJSONResponse: gen.ActionMakeResponseJSONResponse{Body: makeView(c)}}, nil
}

// GetActionMake reads a request to make an action.
func (s *Server) GetActionMake(ctx context.Context, req gen.GetActionMakeRequestObject) (gen.GetActionMakeResponseObject, error) {
	p, err := s.recipePrincipal(ctx, nil)
	if err != nil {
		return nil, err
	}
	c, err := s.recipes.Make(ctx, p.OrgID, p.Mode, req.MakeId)
	if err != nil {
		return nil, recipeError(err)
	}
	return gen.GetActionMake200JSONResponse{ActionMakeResponseJSONResponse: gen.ActionMakeResponseJSONResponse{Body: makeView(c)}}, nil
}

// actionView renders an action. viewer is the actor reading it, so a change
// can say whether they made it; it is empty for a list, which carries no
// changes.
func actionView(r service.ActionRead, mode, viewer string) gen.Action {
	a := r.Action
	apps := a.Apps
	if apps == nil {
		apps = []string{}
	}
	out := gen.Action{
		Id: a.ID, Object: gen.ActionObjectAction, Name: a.Name, Title: r.Title, Group: r.Group,
		Description: a.Description, Status: gen.CapabilityStatus(a.Status), Revision: a.Revision,
		Apps: apps, Runs: runsView(r.Runs),
		CreatedAt: a.CreatedAt.UTC(), UpdatedAt: a.UpdatedAt.UTC(), Livemode: mode == "live",
	}
	if a.ContractVersion > 0 {
		cv, iv := a.ContractVersion, a.ImplementationVersion
		out.ContractVersion, out.ImplementationVersion = &cv, &iv
	}
	if a.MadeByMandate != "" {
		out.Learned = &gen.ActionOrigin{Mandate: a.MadeByMandate, JobTitle: a.MadeByJob, Reason: a.MadeReason}
	}
	if r.UsedIn != nil {
		used := make([]gen.ActionJobUse, len(r.UsedIn))
		for i, u := range r.UsedIn {
			used[i] = gen.ActionJobUse{Mandate: u.MandateID, Title: u.Job, Status: u.Status, Runs: u.Runs, LastAt: u.LastAt.UTC()}
		}
		out.UsedIn = &used
	}
	if r.Changes != nil {
		changes := make([]gen.ActionChange, len(r.Changes))
		for i, c := range r.Changes {
			changes[i] = changeOf(c, viewer)
		}
		out.Changes = &changes
	}
	return out
}

func runsView(r storage.ActionRuns) gen.ActionRuns {
	out := gen.ActionRuns{Count: r.Count, Succeeded: r.Succeeded, Failed: r.Failed}
	if r.Count == 0 {
		return out
	}
	last := r.LastAt.UTC()
	out.LastAt = &last
	if r.LastMandate != "" {
		mandate, job := r.LastMandate, r.LastJob
		out.LastMandate, out.LastJobTitle = &mandate, &job
	}
	return out
}

func changeOf(c storage.ActionChange, viewer string) gen.ActionChange {
	out := gen.ActionChange{
		Revision: c.Revision, Summary: c.Summary, Request: c.Request,
		MadeBy: gen.ActionChangeMadeByPerson, Person: c.CreatedByName,
		ByYou: viewer != "" && c.CreatedBy == viewer, JobTitle: c.Job, CreatedAt: c.CreatedAt.UTC(),
	}
	if c.ContractVersion > 0 {
		cv, iv := c.ContractVersion, c.ImplementationVersion
		out.ContractVersion, out.ImplementationVersion = &cv, &iv
	}
	if c.MandateID != "" {
		mandate := c.MandateID
		out.MadeBy, out.Mandate, out.ByYou = gen.ActionChangeMadeByJob, &mandate, false
	}
	return out
}

func makeView(c service.Change) gen.ActionMake {
	return gen.ActionMake{
		Id: c.Operation.ID, Object: gen.ActionMakeObjectActionMake, Message: c.Message,
		Status: gen.OperationStatus(c.Operation.Status), Summary: nilEmpty(c.Summary),
		ErrorCode: nilEmpty(c.Operation.ErrorCode), Action: nilEmpty(c.CapabilityID),
		CreatedAt: c.Operation.CreatedAt.UTC(), FinishedAt: nullableTime(c.Operation.FinishedAt),
		Livemode: c.Operation.Mode == "live",
	}
}
