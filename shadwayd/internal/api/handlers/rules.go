package handlers

import (
	"context"
	"errors"
	"slices"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulewriter"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListRules serves every member: whoever starts a job sees what asks first.
func (s *Server) ListRules(ctx context.Context, req gen.ListRulesRequestObject) (gen.ListRulesResponseObject, error) {
	p, err := s.rulesPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	list, err := s.rules.List(ctx, p.OrgID, p.Mode, service.RuleFilter{MandateID: derefStr(req.Params.Mandate), CapabilityID: derefStr(req.Params.Capability)})
	if err != nil {
		return nil, rulesError(err)
	}
	page, more, next, err := pageAfter(list, func(r service.RuleRead) string { return r.Rule.ID }, req.Params.Limit, req.Params.After)
	if err != nil {
		return nil, err
	}
	data := make([]gen.Rule, len(page))
	for i, r := range page {
		data[i] = ruleview.Project(r, p.Mode)
	}
	return gen.ListRules200JSONResponse{RuleListResponseJSONResponse: gen.RuleListResponseJSONResponse{
		Body: gen.RuleList{Object: gen.RuleListObjectList, Data: data, HasMore: more, NextCursor: next},
	}}, nil
}

// CreateRule adds a rule. Admin-only.
func (s *Server) CreateRule(ctx context.Context, req gen.CreateRuleRequestObject) (gen.CreateRuleResponseObject, error) {
	p, r, err := s.ruleChange(ctx, req.Body)
	if err != nil {
		return nil, err
	}
	out, err := s.rules.Create(ctx, p.OrgID, p.Mode, p.ActorID, r)
	if err != nil {
		return nil, rulesError(err)
	}
	return gen.CreateRule201JSONResponse{RuleResponseJSONResponse: gen.RuleResponseJSONResponse{Body: ruleview.Project(out, p.Mode)}}, nil
}

// GetRule reads one rule and its recent decisions.
func (s *Server) GetRule(ctx context.Context, req gen.GetRuleRequestObject) (gen.GetRuleResponseObject, error) {
	p, err := s.rulesPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.rules.Get(ctx, p.OrgID, p.Mode, req.RuleId)
	if err != nil {
		return nil, rulesError(err)
	}
	return gen.GetRule200JSONResponse{RuleResponseJSONResponse: gen.RuleResponseJSONResponse{Body: ruleview.Project(out, p.Mode)}}, nil
}

// UpdateRule replaces what a rule says. Admin-only.
func (s *Server) UpdateRule(ctx context.Context, req gen.UpdateRuleRequestObject) (gen.UpdateRuleResponseObject, error) {
	p, r, err := s.ruleChange(ctx, req.Body)
	if err != nil {
		return nil, err
	}
	out, err := s.rules.Update(ctx, p.OrgID, p.Mode, p.ActorID, req.RuleId, r)
	if err != nil {
		return nil, rulesError(err)
	}
	return gen.UpdateRule200JSONResponse{RuleResponseJSONResponse: gen.RuleResponseJSONResponse{Body: ruleview.Project(out, p.Mode)}}, nil
}

// DeleteRule removes a rule. Admin-only.
func (s *Server) DeleteRule(ctx context.Context, req gen.DeleteRuleRequestObject) (gen.DeleteRuleResponseObject, error) {
	p, err := s.rulesPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "change the workspace's rules"); err != nil {
		return nil, err
	}
	if err := s.rules.Delete(ctx, p.OrgID, p.Mode, p.ActorID, req.RuleId); err != nil {
		return nil, rulesError(err)
	}
	return gen.DeleteRule204Response{}, nil
}

// ListCompanyLists serves every member.
func (s *Server) ListCompanyLists(ctx context.Context, req gen.ListCompanyListsRequestObject) (gen.ListCompanyListsResponseObject, error) {
	p, err := s.rulesPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	lists, err := s.rules.CompanyLists(ctx, p.OrgID, p.Mode)
	if err != nil {
		return nil, rulesError(err)
	}
	page, more, next, err := pageAfter(lists, func(l storage.CompanyList) string { return l.ID }, req.Params.Limit, req.Params.After)
	if err != nil {
		return nil, err
	}
	data := make([]gen.CompanyList, len(page))
	for i, l := range page {
		data[i] = companyListView(l, p.Mode)
	}
	return gen.ListCompanyLists200JSONResponse{CompanyListListResponseJSONResponse: gen.CompanyListListResponseJSONResponse{
		Body: gen.CompanyListList{Object: gen.CompanyListListObjectList, Data: data, HasMore: more, NextCursor: next},
	}}, nil
}

// CreateCompanyList adds a list. Admin-only.
func (s *Server) CreateCompanyList(ctx context.Context, req gen.CreateCompanyListRequestObject) (gen.CreateCompanyListResponseObject, error) {
	p, err := s.rulesAdmin(ctx, req.Body != nil)
	if err != nil {
		return nil, err
	}
	l, err := s.rules.CreateCompanyList(ctx, p.OrgID, p.Mode, p.ActorID, req.Body.Name, req.Body.Domains)
	if err != nil {
		return nil, rulesError(err)
	}
	return gen.CreateCompanyList201JSONResponse{CompanyListResponseJSONResponse: gen.CompanyListResponseJSONResponse{Body: companyListView(l, p.Mode)}}, nil
}

// GetCompanyList reads one list.
func (s *Server) GetCompanyList(ctx context.Context, req gen.GetCompanyListRequestObject) (gen.GetCompanyListResponseObject, error) {
	p, err := s.rulesPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	l, err := s.rules.CompanyList(ctx, p.OrgID, p.Mode, req.CompanyListId)
	if err != nil {
		return nil, rulesError(err)
	}
	return gen.GetCompanyList200JSONResponse{CompanyListResponseJSONResponse: gen.CompanyListResponseJSONResponse{Body: companyListView(l, p.Mode)}}, nil
}

// UpdateCompanyList replaces a list's name and domains. Admin-only.
func (s *Server) UpdateCompanyList(ctx context.Context, req gen.UpdateCompanyListRequestObject) (gen.UpdateCompanyListResponseObject, error) {
	p, err := s.rulesAdmin(ctx, req.Body != nil)
	if err != nil {
		return nil, err
	}
	l, err := s.rules.UpdateCompanyList(ctx, p.OrgID, p.Mode, req.CompanyListId, req.Body.Name, req.Body.Domains)
	if err != nil {
		return nil, rulesError(err)
	}
	return gen.UpdateCompanyList200JSONResponse{CompanyListResponseJSONResponse: gen.CompanyListResponseJSONResponse{Body: companyListView(l, p.Mode)}}, nil
}

// DeleteCompanyList removes a list. Admin-only.
func (s *Server) DeleteCompanyList(ctx context.Context, req gen.DeleteCompanyListRequestObject) (gen.DeleteCompanyListResponseObject, error) {
	p, err := s.rulesAdmin(ctx, true)
	if err != nil {
		return nil, err
	}
	if err := s.rules.DeleteCompanyList(ctx, p.OrgID, p.Mode, req.CompanyListId); err != nil {
		return nil, rulesError(err)
	}
	return gen.DeleteCompanyList204Response{}, nil
}

func (s *Server) rulesPrincipal(ctx context.Context) (reqctx.Principal, error) {
	p, err := principal(ctx)
	if err != nil {
		return reqctx.Principal{}, err
	}
	if s.rules == nil {
		return reqctx.Principal{}, apierror.New(apierror.CodeCapabilityUnavailable, "Workspace rules are unavailable on this deployment.")
	}
	return p, nil
}

func (s *Server) rulesAdmin(ctx context.Context, hasBody bool) (reqctx.Principal, error) {
	p, err := s.rulesPrincipal(ctx)
	if err != nil {
		return reqctx.Principal{}, err
	}
	if err := requireWorkspaceAdmin(p, "change the workspace's rules"); err != nil {
		return reqctx.Principal{}, err
	}
	if !hasBody {
		return reqctx.Principal{}, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	return p, nil
}

// ruleChange reads a create or update request as a rule.
func (s *Server) ruleChange(ctx context.Context, body *gen.RuleParams) (reqctx.Principal, rules.Rule, error) {
	p, err := s.rulesAdmin(ctx, body != nil)
	if err != nil {
		return reqctx.Principal{}, rules.Rule{}, err
	}
	return p, ruleFromParams(*body), nil
}

func ruleFromParams(b gen.RuleParams) rules.Rule {
	r := rules.Rule{
		Outcome: rules.Outcome(b.Outcome), Apps: derefSlice(b.Apps),
		Answerer: answererFrom(b.Answerer), Backup: answererFrom(b.Backup), Note: derefStr(b.Note), Off: derefBool(b.Off),
	}
	for _, a := range b.Activities {
		r.Activities = append(r.Activities, rules.Activity(a))
	}
	if b.Instead != nil {
		r.Instead = rules.Instead(*b.Instead)
	}
	if c := b.Conditions; c != nil {
		r.Conditions.AfterJobDue = derefBool(c.AfterJobDue)
		if c.OnCalendarsOf != nil {
			for _, e := range *c.OnCalendarsOf {
				r.Conditions.OnCalendarsOf = append(r.Conditions.OnCalendarsOf, string(e))
			}
		}
		if h := c.OutsideHours; h != nil {
			r.Conditions.Outside = &rules.Hours{Of: rules.HoursOf(h.Of), StartMinute: h.StartMinute, EndMinute: h.EndMinute, TimeZone: derefStr(h.TimeZone)}
		}
		if rc := c.Reaching; rc != nil {
			r.Conditions.Reaching = &rules.Reaching{Outside: derefBool(rc.Outside), FirstTime: derefBool(rc.FirstTime), Lists: derefSlice(rc.Lists)}
		}
		if a := c.Amount; a != nil {
			r.Conditions.Amount = &rules.Amount{Currency: a.Currency, Min: a.Min, Max: a.Max}
		}
	}
	if sc := b.Scope; sc != nil {
		r.Scope = rules.Scope{People: derefSlice(sc.People), Teams: derefSlice(sc.Teams)}
	}
	return r
}

func answererFrom(a *gen.RuleAnswerer) *rules.Answerer {
	if a == nil {
		return nil
	}
	out := &rules.Answerer{Kind: rules.AnswererKind(a.Kind)}
	switch a.Kind {
	case gen.RuleAnswererKindPerson:
		out.Ref = derefStr(a.Person)
	case gen.RuleAnswererKindTeam:
		out.Ref = derefStr(a.Team)
	}
	return out
}

func companyListView(l storage.CompanyList, mode string) gen.CompanyList {
	domains := l.Domains
	if domains == nil {
		domains = []string{}
	}
	return gen.CompanyList{
		Id: l.ID, Object: gen.CompanyListObjectCompanyList, Name: l.Name, Domains: domains,
		CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt, Livemode: mode == "live",
	}
}

func rulesError(err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such rule or company list.")
	case errors.Is(err, storage.ErrCompanyListName):
		return apierror.New(apierror.CodeInvalidParameter, "The workspace already has a list with that name.").WithParam("name")
	}
	return mandateError(err)
}

func nilSlice[T any](s []T) *[]T {
	if len(s) == 0 {
		return nil
	}
	c := slices.Clone(s)
	return &c
}

func derefBool(p *bool) bool { return p != nil && *p }

// PreviewRule shows a rule before it is saved, from a sentence or from its
// fields. Admin-only, like changing the rules.
func (s *Server) PreviewRule(ctx context.Context, req gen.PreviewRuleRequestObject) (gen.PreviewRuleResponseObject, error) {
	p, err := s.rulesAdmin(ctx, req.Body != nil)
	if err != nil {
		return nil, err
	}
	b := req.Body
	if (b.Sentence == nil) == (b.Rule == nil) {
		return nil, apierror.New(apierror.CodeInvalidRequest, "Send either a sentence or a rule's fields.")
	}
	var (
		preview service.RulePreview
		note    string
	)
	if b.Sentence != nil {
		preview, note, err = s.rules.Write(ctx, p.OrgID, p.Mode, p.HumanUserID, *b.Sentence)
	} else {
		preview, err = s.rules.Preview(ctx, p.OrgID, p.Mode, ruleFromParams(*b.Rule))
	}
	var cannot *rulewriter.CannotError
	switch {
	case errors.As(err, &cannot):
		return gen.PreviewRule200JSONResponse{RulePreviewResponseJSONResponse: gen.RulePreviewResponseJSONResponse{Body: gen.RulePreview{
			Object: gen.RulePreviewObjectRulePreview, Covers: []gen.RuleID{}, Cannot: &cannot.Reason,
		}}}, nil
	case errors.Is(err, service.ErrNoRuleWriter):
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Writing rules from a sentence is not set up on this deployment. Send the rule's fields instead.")
	case err != nil:
		return nil, rulesError(err)
	}
	rule := ruleview.Project(preview.Read, p.Mode)
	rule.Id = ""
	covers := preview.Covers
	if covers == nil {
		covers = []string{}
	}
	return gen.PreviewRule200JSONResponse{RulePreviewResponseJSONResponse: gen.RulePreviewResponseJSONResponse{Body: gen.RulePreview{
		Object: gen.RulePreviewObjectRulePreview, Rule: &rule, Covers: covers,
		CoveredBy: nilEmpty(preview.CoveredBy), Note: nilEmpty(note),
	}}}, nil
}

// pageAfter pages a short, fully read list in its own order: after is the id
// of the last item of the previous page.
func pageAfter[T any](items []T, id func(T) string, limit *gen.Limit, after *gen.After) ([]T, bool, *string, error) {
	start := 0
	if a := derefStr(after); a != "" {
		i := slices.IndexFunc(items, func(t T) bool { return id(t) == a })
		if i < 0 {
			return nil, false, nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		start = i + 1
	}
	end := min(start+resolveLimit(limit), len(items))
	page := items[start:end]
	if end == len(items) {
		return page, false, nil, nil
	}
	next := id(items[end-1])
	return page, true, &next, nil
}
