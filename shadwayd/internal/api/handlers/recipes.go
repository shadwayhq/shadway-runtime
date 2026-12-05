package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// requirePublisher gates publishing, changing, restoring and archiving.
func requirePublisher(p reqctx.Principal) error {
	if p.HumanUserID == "" || p.OrgAdmin || p.Publisher {
		return nil
	}
	return apierror.New(apierror.CodeAuthorityLimitExceeded, "You need permission to publish actions and automations in this workspace.")
}

func (s *Server) recipePrincipal(ctx context.Context, gate func(reqctx.Principal) error) (reqctx.Principal, error) {
	p, err := principal(ctx)
	if err != nil {
		return reqctx.Principal{}, err
	}
	if s.recipes == nil {
		return reqctx.Principal{}, apierror.New(apierror.CodeCapabilityUnavailable, "Custom actions and automations are not available on this deployment.")
	}
	if gate != nil {
		if err := gate(p); err != nil {
			return reqctx.Principal{}, err
		}
	}
	return p, nil
}

// PublishAction publishes a new action managed in code.
func (s *Server) PublishAction(ctx context.Context, req gen.PublishActionRequestObject) (gen.PublishActionResponseObject, error) {
	p, err := s.recipePrincipal(ctx, requirePublisher)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	graph, err := json.Marshal(req.Body.Graph)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	pub, err := s.recipes.PublishAction(ctx, p.OrgID, p.Mode, service.NewAction{
		Name: req.Body.Name, Description: req.Body.Description, Graph: graph, ActorID: p.ActorID,
	})
	if err != nil {
		return nil, recipeError(err)
	}
	body, err := revisionView(pub.Revision, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.PublishAction201JSONResponse{CapabilityRevisionResponseJSONResponse: gen.CapabilityRevisionResponseJSONResponse{Body: body}}, nil
}

func (s *Server) PublishCapabilityRevision(ctx context.Context, req gen.PublishCapabilityRevisionRequestObject) (gen.PublishCapabilityRevisionResponseObject, error) {
	p, err := s.recipePrincipal(ctx, requirePublisher)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	graph, err := json.Marshal(req.Body.Graph)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	r := service.RevisionRequest{ExpectedRevision: req.Body.ExpectedRevision, Description: req.Body.Description, Graph: graph, ActorID: p.ActorID}
	if req.Body.Kind != nil {
		r.Kind = recipe.Kind(*req.Body.Kind)
	}
	pub, err := s.recipes.PublishRevision(ctx, p.OrgID, p.Mode, req.CapabilityId, r)
	if err != nil {
		return nil, recipeError(err)
	}
	body, err := revisionView(pub.Revision, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.PublishCapabilityRevision201JSONResponse{CapabilityRevisionResponseJSONResponse: gen.CapabilityRevisionResponseJSONResponse{Body: body}}, nil
}

func (s *Server) GetCapabilityRevision(ctx context.Context, req gen.GetCapabilityRevisionRequestObject) (gen.GetCapabilityRevisionResponseObject, error) {
	p, err := s.recipePrincipal(ctx, nil)
	if err != nil {
		return nil, err
	}
	rev, err := s.recipes.Revision(ctx, p.OrgID, p.Mode, req.CapabilityId, req.Revision)
	if err != nil {
		return nil, recipeError(err)
	}
	body, err := revisionView(rev, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetCapabilityRevision200JSONResponse{CapabilityRevisionResponseJSONResponse: gen.CapabilityRevisionResponseJSONResponse{Body: body}}, nil
}

func (s *Server) ListCapabilityRevisions(ctx context.Context, req gen.ListCapabilityRevisionsRequestObject) (gen.ListCapabilityRevisionsResponseObject, error) {
	p, err := s.recipePrincipal(ctx, nil)
	if err != nil {
		return nil, err
	}
	page, err := s.recipes.ListRevisions(ctx, p.OrgID, p.Mode, req.CapabilityId, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, recipeError(err)
	}
	data := make([]gen.CapabilityRevision, len(page.Revisions))
	for i, r := range page.Revisions {
		if data[i], err = revisionView(r, p.Mode); err != nil {
			return nil, apierror.Internal(err)
		}
	}
	return gen.ListCapabilityRevisions200JSONResponse{CapabilityRevisionListResponseJSONResponse: gen.CapabilityRevisionListResponseJSONResponse{
		Body: gen.CapabilityRevisionList{Object: gen.CapabilityRevisionListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// RestoreCapabilityRevision publishes an earlier revision again; it is how
// a change is undone.
func (s *Server) RestoreCapabilityRevision(ctx context.Context, req gen.RestoreCapabilityRevisionRequestObject) (gen.RestoreCapabilityRevisionResponseObject, error) {
	p, err := s.recipePrincipal(ctx, requirePublisher)
	if err != nil {
		return nil, err
	}
	pub, err := s.recipes.Restore(ctx, p.OrgID, p.Mode, p.ActorID, req.CapabilityId, req.Revision)
	if err != nil {
		return nil, recipeError(err)
	}
	body, err := revisionView(pub.Revision, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.RestoreCapabilityRevision201JSONResponse{CapabilityRevisionResponseJSONResponse: gen.CapabilityRevisionResponseJSONResponse{Body: body}}, nil
}

// CreateCapabilityChange asks Shadway to change an action as the person
// describes it.
func (s *Server) CreateCapabilityChange(ctx context.Context, req gen.CreateCapabilityChangeRequestObject) (gen.CreateCapabilityChangeResponseObject, error) {
	p, err := s.recipePrincipal(ctx, requirePublisher)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	c, err := s.recipes.RequestChange(ctx, p.OrgID, p.Mode, p.ActorID, req.CapabilityId, req.Body.Message)
	if err != nil {
		return nil, recipeError(err)
	}
	body, err := changeView(c)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.CreateCapabilityChange202JSONResponse{CapabilityChangeResponseJSONResponse: gen.CapabilityChangeResponseJSONResponse{Body: body}}, nil
}

// GetCapabilityChange reads a change to an action.
func (s *Server) GetCapabilityChange(ctx context.Context, req gen.GetCapabilityChangeRequestObject) (gen.GetCapabilityChangeResponseObject, error) {
	p, err := s.recipePrincipal(ctx, nil)
	if err != nil {
		return nil, err
	}
	c, err := s.recipes.Change(ctx, p.OrgID, p.Mode, req.CapabilityId, req.ChangeId)
	if err != nil {
		return nil, recipeError(err)
	}
	body, err := changeView(c)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetCapabilityChange200JSONResponse{CapabilityChangeResponseJSONResponse: gen.CapabilityChangeResponseJSONResponse{Body: body}}, nil
}

func changeView(c service.Change) (gen.CapabilityChange, error) {
	out := gen.CapabilityChange{
		Id: c.Operation.ID, Object: gen.CapabilityChangeObjectCapabilityChange, Capability: c.CapabilityID,
		Message: c.Message, Status: gen.OperationStatus(c.Operation.Status),
		Summary: nilEmpty(c.Summary), ErrorCode: nilEmpty(c.Operation.ErrorCode),
		CreatedAt: c.Operation.CreatedAt.UTC(), FinishedAt: nullableTime(c.Operation.FinishedAt),
		Livemode: c.Operation.Mode == "live",
	}
	if c.Revision != nil {
		rev, err := revisionView(*c.Revision, c.Operation.Mode)
		if err != nil {
			return gen.CapabilityChange{}, err
		}
		out.Revision = &rev
	}
	return out, nil
}

func (s *Server) ArchiveCapability(ctx context.Context, req gen.ArchiveCapabilityRequestObject) (gen.ArchiveCapabilityResponseObject, error) {
	p, err := s.recipePrincipal(ctx, requirePublisher)
	if err != nil {
		return nil, err
	}
	c, err := s.recipes.Archive(ctx, p.OrgID, p.Mode, req.CapabilityId)
	if err != nil {
		return nil, recipeError(err)
	}
	view, err := capabilityView(c, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.ArchiveCapability200JSONResponse{CapabilityResponseJSONResponse: gen.CapabilityResponseJSONResponse{Body: view}}, nil
}

func (s *Server) ListCapabilityUsages(ctx context.Context, req gen.ListCapabilityUsagesRequestObject) (gen.ListCapabilityUsagesResponseObject, error) {
	p, err := s.recipePrincipal(ctx, nil)
	if err != nil {
		return nil, err
	}
	page, err := s.recipes.Usages(ctx, p.OrgID, p.Mode, req.CapabilityId, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, recipeError(err)
	}
	data := make([]gen.CapabilityUsage, len(page.Usages))
	for i, u := range page.Usages {
		data[i] = gen.CapabilityUsage{
			Object: gen.CapabilityUsageObjectCapabilityUsage, Kind: gen.CapabilityUsageKind(u.Kind),
			Id: u.ID, Label: truncateLabel(u.Label), Status: u.Status,
		}
	}
	return gen.ListCapabilityUsages200JSONResponse{CapabilityUsageListResponseJSONResponse: gen.CapabilityUsageListResponseJSONResponse{
		Body: gen.CapabilityUsageList{Object: gen.CapabilityUsageListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// recipeError maps recipe use-case failures to the wire.
func recipeError(err error) error {
	var invalid *service.RecipeInvalidError
	var graphErr *service.RecipeGraphError
	switch {
	case errors.As(err, &invalid):
		msg := "The recipe is not ready to publish."
		if len(invalid.Problems) > 0 {
			p := invalid.Problems[0]
			msg = p.Message
			if p.Node != "" {
				msg = fmt.Sprintf("Step %q: %s", p.Node, p.Message)
			}
			if n := len(invalid.Problems) - 1; n > 0 {
				msg += fmt.Sprintf(" (and %d more problem%s)", n, pluralS(n))
			}
		}
		return apierror.New(apierror.CodeInvalidRequest, msg).WithParam("graph")
	case errors.As(err, &graphErr):
		return apierror.New(apierror.CodeInvalidParameter, "The recipe graph could not be read: "+graphErr.Err.Error()).WithParam("graph")
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such capability, revision or change.")
	case errors.Is(err, storage.ErrRevisionConflict):
		return apierror.New(apierror.CodeConflict, "Someone published a newer revision since you read this one. Reload it and apply your change on top.").WithParam("expected_revision")
	case errors.Is(err, storage.ErrCapabilityNameTaken):
		return apierror.New(apierror.CodeConflict, "A capability with this name already exists. Publish a new revision of it instead.").WithParam("name")
	case errors.Is(err, storage.ErrKindMismatch):
		return apierror.New(apierror.CodeInvalidState, "An action stays an action and an automation stays an automation. Create a new capability to change what it is.").WithParam("kind")
	case errors.Is(err, storage.ErrCapabilityArchived):
		return apierror.New(apierror.CodeInvalidState, "This capability is archived and cannot change.")
	case errors.Is(err, service.ErrRecipeBuiltIn):
		return apierror.New(apierror.CodeInvalidState, "Built-in capabilities are not built from recipes.")
	case errors.Is(err, service.ErrRecipeNoGraph):
		return apierror.New(apierror.CodeInvalidState, "This capability has no published recipe.")
	case errors.Is(err, service.ErrChangeMessage):
		return apierror.New(apierror.CodeInvalidParameter, "Say what should be different, in at most 4000 characters.").WithParam("message")
	case errors.Is(err, service.ErrNotAnAction):
		return apierror.New(apierror.CodeInvalidState, "Only actions Shadway runs from steps can be changed this way.")
	case errors.Is(err, service.ErrInvalidCursor):
		return apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
	default:
		return apierror.Internal(err)
	}
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func truncateLabel(s string) string {
	const max = 200
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// graphEdgesEmpty returns an empty, non-nil edge list of the generated type.
func graphEdgesEmpty() []struct {
	From string                    `json:"from"`
	Port *gen.RecipeGraphEdgesPort `json:"port,omitempty"`
	To   string                    `json:"to"`
} {
	return []struct {
		From string                    `json:"from"`
		Port *gen.RecipeGraphEdgesPort `json:"port,omitempty"`
		To   string                    `json:"to"`
	}{}
}

func revisionView(r storage.CapabilityRevision, mode string) (gen.CapabilityRevision, error) {
	input, err := unmarshalSchema(r.InputSchema)
	if err != nil {
		return gen.CapabilityRevision{}, err
	}
	output, err := unmarshalSchema(r.OutputSchema)
	if err != nil {
		return gen.CapabilityRevision{}, err
	}
	out := gen.CapabilityRevision{
		Id: r.ID, Object: gen.CapabilityRevisionObjectCapabilityRevision, Capability: r.CapabilityID,
		Revision: r.Revision, Kind: gen.CapabilityKind(kindOrAction(r.Kind)), Description: r.Description,
		Effect: gen.CapabilityEffect(r.Effect), InputSchema: input, OutputSchema: output,
		CreatedAt: r.CreatedAt, Livemode: mode == "live",
	}
	if len(r.Graph) > 0 {
		var graph gen.RecipeGraph
		if err := json.Unmarshal(r.Graph, &graph); err != nil {
			return gen.CapabilityRevision{}, fmt.Errorf("handlers: decode revision graph: %w", err)
		}
		if graph.Edges == nil {
			graph.Edges = graphEdgesEmpty()
		}
		if graph.Nodes == nil {
			graph.Nodes = []gen.RecipeNode{}
		}
		hash := r.GraphHash
		out.Graph, out.GraphHash = &graph, &hash
	}
	apps := r.Apps
	if apps == nil {
		apps = []string{}
	}
	out.Apps = &apps
	out.Title, out.Summary, out.Request, out.Reason = nilEmpty(r.Title), nilEmpty(r.Summary), nilEmpty(r.Request), nilEmpty(r.Reason)
	out.Mandate = nilEmpty(r.MandateID)
	if r.ContractVersion > 0 {
		cv, iv := r.ContractVersion, r.ImplementationVersion
		out.ContractVersion, out.ImplementationVersion = &cv, &iv
	}
	if len(r.Contract) > 0 {
		var contract gen.ActionContract
		if err := json.Unmarshal(r.Contract, &contract); err != nil {
			return gen.CapabilityRevision{}, fmt.Errorf("handlers: decode contract: %w", err)
		}
		out.Contract = &contract
	}
	if safety := service.SafetyOf(r.Authorize); safety != nil {
		raw, err := json.Marshal(safety)
		if err != nil {
			return gen.CapabilityRevision{}, fmt.Errorf("handlers: encode safety: %w", err)
		}
		var view gen.RecipeSafety
		if err := json.Unmarshal(raw, &view); err != nil {
			return gen.CapabilityRevision{}, fmt.Errorf("handlers: decode safety: %w", err)
		}
		if view.Writes == nil {
			view.Writes = []gen.RecipeWriteFact{}
		}
		if view.Connectors == nil {
			view.Connectors = []string{}
		}
		for i := range view.Writes {
			if view.Writes[i].VerifiedBy == nil {
				view.Writes[i].VerifiedBy = []string{}
			}
		}
		out.Safety = &view
	}
	return out, nil
}

func kindOrAction(kind string) string {
	if kind == "" {
		return string(recipe.KindAction)
	}
	return kind
}
