// Package replies reads replies to question emails. The email provider
// receives mail for the reply domain and posts an email.received webhook; the
// handler fetches the message, reads it against the question its reply
// address belongs to, and answers the question as the person it was sent to.
//
// A reply only answers when it is signed by the provider, comes from the
// address the question went to, and passes DMARC: a From header alone is
// forgeable.
package replies

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// signatureTolerance bounds how old a signed delivery may be, so a captured
// request cannot be replayed later.
const signatureTolerance = 5 * time.Minute

// maxBody bounds the webhook body; it carries metadata only.
const maxBody = 256 << 10

// Links is the slice of the answer-link service the handler drives.
type Links interface {
	ReplyTarget(ctx context.Context, address string) (storage.DecisionLink, shadway.Ask, error)
	AnswerByReply(ctx context.Context, link storage.DecisionLink, from string, authenticated bool, answer shadway.AskAnswer) (storage.Approval, error)
}

// Received is the part of a received email the handler reads.
type Received struct {
	From string
	Text string
	HTML string
	// Authenticated is true when the sender passed DMARC.
	Authenticated bool
}

// Fetcher retrieves a received email's content by its provider id.
type Fetcher func(ctx context.Context, emailID string) (Received, error)

// Handler serves POST /ingress/replies.
type Handler struct {
	// Secret is the webhook signing secret ("whsec_..." as the provider
	// shows it).
	Secret string
	Links  Links
	Fetch  Fetcher
	Logger *slog.Logger
	Now    func() time.Time
}

// Register mounts the handler.
func (h *Handler) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	mux.Handle("POST /ingress/replies", wrap(h))
}

// ServeHTTP verifies, reads and answers one reply. It returns 2xx for
// anything a retry cannot change (not a reply, not from the person asked, an
// answer the question does not take) and 5xx when the provider should retry.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err := h.verify(r.Header, body); err != nil {
		h.Logger.Warn("replies: rejected an unsigned delivery", "err", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var event struct {
		Type string `json:"type"`
		Data struct {
			EmailID string   `json:"email_id"`
			From    string   `json:"from"`
			To      []string `json:"to"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}
	if event.Type != "email.received" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := h.handle(r.Context(), event.Data.EmailID, event.Data.To); err != nil {
		h.Logger.Error("replies: could not read a reply; the provider will retry", "email", event.Data.EmailID, "err", err)
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handle(ctx context.Context, emailID string, to []string) error {
	var received *Received
	for _, address := range to {
		link, q, err := h.Links.ReplyTarget(ctx, address)
		if errors.Is(err, service.ErrLinkNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if received == nil {
			r, err := h.Fetch(ctx, emailID)
			if err != nil {
				return fmt.Errorf("fetch email %s: %w", emailID, err)
			}
			received = &r
		}
		text := received.Text
		if strings.TrimSpace(text) == "" {
			text = htmlText(received.HTML)
		}
		answer, ok := Parse(text, q)
		if !ok {
			h.Logger.Info("replies: a reply answered nothing", "email", emailID, "approval", link.ApprovalID)
			continue
		}
		approval, err := h.Links.AnswerByReply(ctx, link, received.From, received.Authenticated, answer)
		var domain *ontology.Error
		switch {
		case errors.Is(err, service.ErrReplyNotFromRecipient), errors.Is(err, service.ErrLinkRecipientLeft), errors.As(err, &domain):
			h.Logger.Info("replies: a reply was not accepted", "email", emailID, "approval", link.ApprovalID, "reason", err)
			continue
		case err != nil:
			return err
		}
		h.Logger.Info("replies: answered by email", "approval", approval.ID, "status", approval.Status)
	}
	return nil
}

// verify checks the provider's svix signature over "id.timestamp.body".
func (h *Handler) verify(header http.Header, body []byte) error {
	id, stamp, sigs := header.Get("svix-id"), header.Get("svix-timestamp"), header.Get("svix-signature")
	if id == "" || stamp == "" || sigs == "" {
		return errors.New("missing signature headers")
	}
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return errors.New("bad timestamp")
	}
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	if d := now.Sub(time.Unix(seconds, 0)); d > signatureTolerance || d < -signatureTolerance {
		return errors.New("timestamp outside tolerance")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(h.Secret, "whsec_"))
	if err != nil || len(key) == 0 {
		return errors.New("signing secret is not configured")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + stamp + "."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, part := range strings.Fields(sigs) {
		version, sig, ok := strings.Cut(part, ",")
		if !ok || version != "v1" {
			continue
		}
		got, err := base64.StdEncoding.DecodeString(sig)
		if err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return errors.New("no matching signature")
}

var (
	htmlBreak = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/li|/tr)[^>]*>`)
	htmlTag   = regexp.MustCompile(`<[^>]+>`)
	htmlQuote = regexp.MustCompile(`(?is)<blockquote.*$|<div class="gmail_quote.*$`)
)

// htmlText is a reply's text when it came as HTML only: quotes dropped, tags
// to line breaks, entities for the common few.
func htmlText(html string) string {
	html = htmlQuote.ReplaceAllString(html, "")
	html = htmlBreak.ReplaceAllString(html, "\n")
	html = htmlTag.ReplaceAllString(html, "")
	return strings.NewReplacer("&nbsp;", " ", "&amp;", "&", "&lt;", "<", "&gt;", ">", "&#39;", "'", "&quot;", `"`).Replace(html)
}
