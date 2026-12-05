// Package answerlinks serves answer links: how a person answers a question
// from an email or a text without signing in. The dashboard's answer page is
// the only intended caller, server to server.
//
// The token rides in the request body, never the path: paths are logged, and
// a token in a log is a working link to answer as someone else.
package answerlinks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/approvalview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Links is the service the handler drives.
type Links interface {
	Open(ctx context.Context, token string) (service.LinkedDecision, error)
	Answer(ctx context.Context, token string, answer shadway.AskAnswer) (storage.Approval, error)
}

// Handler serves POST /v1/answer_links/open and /v1/answer_links/answer.
type Handler struct {
	Links Links
}

// Register mounts the handler's routes.
func (h *Handler) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	mux.Handle("POST /v1/answer_links/open", wrap(http.HandlerFunc(h.open)))
	mux.Handle("POST /v1/answer_links/answer", wrap(http.HandlerFunc(h.answer)))
}

// view is what the answer page renders.
type view struct {
	Approval  gen.Approval `json:"approval"`
	Workspace string       `json:"workspace"`
	// Channel is how the link was sent, so the page can say "You picked 1 in
	// the email".
	Channel string `json:"channel"`
	// AnsweredHere is true when this link's answer is the one that won.
	AnsweredHere bool `json:"answered_here"`
	// Outside is a link for someone outside the workspace, answering as
	// Recipient on behalf of nobody: the page then says who asked (Starter)
	// and that no account is needed.
	Outside   bool   `json:"outside"`
	Starter   string `json:"starter,omitempty"`
	Recipient string `json:"recipient,omitempty"`
}

func (h *Handler) open(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &body) {
		return
	}
	linked, err := h.Links.Open(r.Context(), body.Token)
	if err != nil {
		failWith(w, err)
		return
	}
	reply(w, linked)
}

func (h *Handler) answer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token    string `json:"token"`
		ChoiceID string `json:"choice_id"`
		Text     string `json:"text"`
		Note     string `json:"note"`
	}
	if !decode(w, r, &body) {
		return
	}
	if _, err := h.Links.Answer(r.Context(), body.Token, shadway.AskAnswer{
		ChoiceID: body.ChoiceID, Text: body.Text, Note: body.Note, Channel: shadway.AnswerChannelLink,
	}); err != nil {
		failWith(w, err)
		return
	}
	// Re-read so the page shows what won, whichever channel answered first.
	linked, err := h.Links.Open(r.Context(), body.Token)
	if err != nil {
		failWith(w, err)
		return
	}
	reply(w, linked)
}

func reply(w http.ResponseWriter, linked service.LinkedDecision) {
	approval, link := linked.Approval, linked.Link
	projected, err := approvalview.Project(approval)
	if err != nil {
		fail(w, http.StatusInternalServerError, "internal", "Something went wrong. Try again.")
		return
	}
	who := link.RecipientActor
	if link.Outside() {
		who = "email:" + link.RecipientEmail
		// An outside person sees the question, not the workspace's internals.
		projected.Metadata = nil
		projected.Assignees = nil
		projected.Route = nil
	}
	writeJSON(w, http.StatusOK, view{
		Approval: projected, Workspace: link.OrgName, Channel: link.Channel,
		AnsweredHere: link.AnsweredAt != nil || (projected.Answer != nil && projected.Answer.AnsweredBy != nil &&
			*projected.Answer.AnsweredBy == who),
		Outside: link.Outside(), Starter: linked.StarterName, Recipient: link.RecipientEmail,
	})
}

func failWith(w http.ResponseWriter, err error) {
	var domain *ontology.Error
	switch {
	case errors.Is(err, service.ErrLinkNotFound):
		fail(w, http.StatusNotFound, "not_found", "This link isn't valid. Open the question in Shadway instead.")
	case errors.Is(err, service.ErrLinkRecipientLeft):
		fail(w, http.StatusForbidden, "permission_denied", "You're no longer in this workspace, so this link can't answer.")
	case errors.Is(err, service.ErrNotAssignee):
		fail(w, http.StatusForbidden, "permission_denied", "This question was sent to someone else.")
	case errors.As(err, &domain):
		fail(w, http.StatusBadRequest, string(domain.Code), domain.Msg)
	default:
		fail(w, http.StatusInternalServerError, "internal", "Something went wrong. Try again.")
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", "Check your answer and try again.")
		return false
	}
	return true
}

func fail(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
