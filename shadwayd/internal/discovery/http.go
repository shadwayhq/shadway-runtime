package discovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

const maxBodyBytes = 16 << 10

// Handlers serves the discovery routes. They are signed-in-person routes:
// suggestions come from a person's own mailbox, so an API key cannot call
// them.
type Handlers struct{ s *Service }

// Handlers returns the HTTP handlers over the service.
func (s *Service) Handlers() Handlers { return Handlers{s: s} }

// Register mounts the routes on mux behind chain, which must authenticate.
func (h Handlers) Register(mux *http.ServeMux, chain func(http.Handler) http.Handler) {
	mux.Handle("GET /v1/discovery", chain(http.HandlerFunc(h.get)))
	mux.Handle("POST /v1/discovery", chain(http.HandlerFunc(h.start)))
	mux.Handle("POST /v1/discovery/jobs/{job_id}/dismiss", chain(http.HandlerFunc(h.dismiss)))
	mux.Handle("POST /v1/discovery/preview", chain(http.HandlerFunc(h.preview)))
}

func person(w http.ResponseWriter, r *http.Request) (Person, bool) {
	p, ok := reqctx.PrincipalFrom(r.Context())
	if !ok {
		apierror.Write(w, r, apierror.Internal(errors.New("discovery: no authenticated principal in context")))
		return Person{}, false
	}
	if p.HumanUserID == "" {
		apierror.Write(w, r, apierror.New(apierror.CodeInvalidRequest, "Suggestions are only available to a signed-in person."))
		return Person{}, false
	}
	return Person{OrgID: p.OrgID, Mode: p.Mode, UserID: p.HumanUserID}, true
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		apierror.Write(w, r, apierror.New(apierror.CodeInvalidRequest, "The request body could not be read."))
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		apierror.Write(w, r, apierror.New(apierror.CodeInvalidRequest, "The request body is not a valid JSON object for this operation."))
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h Handlers) get(w http.ResponseWriter, r *http.Request) {
	who, ok := person(w, r)
	if !ok {
		return
	}
	v, err := h.s.Get(r.Context(), who)
	if err != nil {
		apierror.Write(w, r, apierror.Internal(err))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type startBody struct {
	Email        string  `json:"email"`
	DisplayName  string  `json:"display_name"`
	TimeZone     string  `json:"time_zone"`
	MailboxID    string  `json:"mailbox_id"`
	WorkHint     *string `json:"work_hint"`
	WorksForSelf bool    `json:"works_for_self"`
}

func (h Handlers) start(w http.ResponseWriter, r *http.Request) {
	who, ok := person(w, r)
	if !ok {
		return
	}
	var b startBody
	if !decode(w, r, &b) {
		return
	}
	if len(b.Email) > 320 || len(b.DisplayName) > 200 || len(b.TimeZone) > 64 || len(b.MailboxID) > 64 || (b.WorkHint != nil && len(*b.WorkHint) > 200) {
		apierror.Write(w, r, apierror.New(apierror.CodeInvalidParameter, "A field is too long."))
		return
	}
	v, err := h.s.Start(r.Context(), who, StartInput{
		Email: b.Email, DisplayName: b.DisplayName, TimeZone: b.TimeZone,
		MailboxID: strings.TrimSpace(b.MailboxID), WorkHint: b.WorkHint, WorksForSelf: b.WorksForSelf,
	})
	if errors.Is(err, ErrMailboxNotReady) {
		apierror.Write(w, r, apierror.New(apierror.CodeInvalidState, "That mailbox isn’t a Gmail or Outlook inbox you connected.").WithParam("mailbox_id"))
		return
	}
	if err != nil {
		apierror.Write(w, r, apierror.Internal(err))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (h Handlers) dismiss(w http.ResponseWriter, r *http.Request) {
	who, ok := person(w, r)
	if !ok {
		return
	}
	id := r.PathValue("job_id")
	if id == "" || len(id) > 80 {
		apierror.Write(w, r, apierror.New(apierror.CodeInvalidParameter, "job_id is not valid.").WithParam("job_id"))
		return
	}
	if err := h.s.Dismiss(r.Context(), who, id); err != nil {
		apierror.Write(w, r, apierror.Internal(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type previewBody struct {
	Text     string `json:"text"`
	TimeZone string `json:"time_zone"`
}

func (h Handlers) preview(w http.ResponseWriter, r *http.Request) {
	if _, ok := person(w, r); !ok {
		return
	}
	var b previewBody
	if !decode(w, r, &b) {
		return
	}
	p, err := h.s.Preview(r.Context(), b.Text, b.TimeZone)
	if err != nil {
		// A preview is a nicety: an empty one keeps the box usable.
		h.s.log.Warn("discovery: preview", "error", err)
		p = Preview{}
	}
	writeJSON(w, http.StatusOK, p)
}
