// Package gmail is the correspondence evidence source backed by a principal's
// Gmail mailbox, reached through Composio's tool-execution API. Search stages
// message candidates and Fetch turns a chosen message id into a stored
// email_message artifact. It is stdlib-only, so it lives in the core module
// beside the in-memory fake rather than in providers/mailbox, which is a
// separate module whose Composio client is internal and cannot be imported.
//
// A mailbox has one scope dimension, the Gmail label: Scope.Include["label"]
// restricts results to messages carrying the listed labels and
// Scope.Exclude["label"] removes them, appended to the Gmail search as
// label:X / -label:X. It declares no other scope key; a scope it cannot express
// is refused rather than silently widened.
package gmail

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"
)

// scopeKeyLabel is the one scope dimension a mailbox source enforces.
const scopeKeyLabel = "label"

// Composio tool slugs the adapter drives.
const (
	slugFetchEmails = "GMAIL_FETCH_EMAILS"
	slugFetchByID   = "GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID"
)

// Config configures the source. APIKey is the deployment's Composio key;
// UserID and ConnectedAccountID name the delegated principal whose mailbox the
// source reads. All three are construction-time material that never rides in a
// task, a candidate, or an error.
type Config struct {
	APIKey             string
	BaseURL            string
	UserID             string
	ConnectedAccountID string
	HTTPClient         *http.Client
}

// Source implements source.EvidenceSource and source.Searcher over a mailbox.
type Source struct {
	client  *client
	user    string
	account string
	desc    source.Descriptor
}

var (
	_ source.EvidenceSource = (*Source)(nil)
	_ source.Searcher       = (*Source)(nil)
)

// New builds a source. An empty API key is a wiring error.
func New(cfg Config) (*Source, error) {
	c, err := newClient(cfg.APIKey, cfg.BaseURL, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	return &Source{
		client:  c,
		user:    cfg.UserID,
		account: cfg.ConnectedAccountID,
		desc: source.Descriptor{
			Kind:        source.KindGmail,
			Domains:     []source.InformationDomain{source.DomainCorrespondence},
			ObjectKinds: []artifact.Kind{artifact.KindEmailMessage, artifact.KindEmailAttachment},
			Modes:       source.Modes{Search: true},
			Freshness:   source.FreshnessLive,
			// A mailbox holds correspondence; a signed attachment it carries
			// classifies higher on its own content at citation time, which is why
			// signed_agreement is listed alongside correspondence.
			PossibleSourceClasses: []epistemic.SourceClass{
				epistemic.SourceCorrespondence, epistemic.SourceSignedAgreement,
			},
			// The floor is verified_counterparty, not verified_origin: the fetch
			// runs against the principal's authenticated Gmail connection, so a
			// message provably arrived in that account through an authenticated
			// channel — stronger than the open web's unverified. It is not
			// verified_origin because a mailbox accepts mail from arbitrary,
			// possibly-spoofed senders, so the source cannot vouch for the
			// sender's identity; that is judged per message on its own content
			// (DKIM/SPF, signatures) one layer up.
			AuthenticityFloor: epistemic.AuthenticityVerifiedCounterparty,
		},
	}, nil
}

// Descriptor implements source.EvidenceSource.
func (s *Source) Descriptor() source.Descriptor { return s.desc }

// Search runs one Gmail search inside the request scope. It defines no
// adapter-level filter: a mailbox narrows through the Gmail query and its
// labels, so any Filters key is refused rather than silently ignored, and a
// caller never believes a constraint was applied that was not.
func (s *Source) Search(ctx context.Context, req source.SearchRequest) (source.SearchResult, error) {
	if len(req.Filters) > 0 {
		return source.SearchResult{}, source.ErrUnsupportedFilter
	}
	q, err := s.buildQuery(req)
	if err != nil {
		return source.SearchResult{}, err
	}
	limit := req.Limit
	if limit <= 0 || limit > source.MaxCandidates {
		limit = source.MaxCandidates
	}

	resp, err := s.client.executeTool(ctx, slugFetchEmails, s.request(map[string]any{
		"query":       q,
		"max_results": float64(limit),
	}))
	if err != nil {
		return source.SearchResult{}, err
	}
	// A tool that ran but failed yields no candidates rather than an error: a
	// search that matched nothing and a search Gmail refused are both "no
	// results" to the planner, and neither should look like a transport fault.
	if !resp.Successful {
		return source.SearchResult{}, nil
	}

	messages := asList(resp.Data["messages"])
	out := source.SearchResult{}
	if len(messages) > limit {
		messages = messages[:limit]
		out.Truncated = true
	}
	for _, item := range messages {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := firstString(m, "messageId", "message_id", "id")
		if id == "" {
			continue
		}
		out.Candidates = append(out.Candidates, source.Candidate{
			// SourceInstanceID is left empty: the retriever stamps the instance
			// id when it normalizes the candidate. ExternalID is the message id.
			Ref:       source.Ref{ExternalID: id},
			Title:     firstString(m, "subject", "Subject"),
			Snippet:   clipRunes(firstString(m, "snippet", "messageText", "message_text", "preview", "body"), source.MaxSnippetRunes),
			Kind:      artifact.KindEmailMessage,
			CreatedAt: epochMillis(m, "internalDate", "internal_date", "messageTimestamp", "message_timestamp"),
			URI:       messageURI(id),
			Security:  s.security(),
		})
	}
	return out, nil
}

// Fetch reads the full body of the ref's message as an email_message artifact.
// A message id the principal cannot read — gone or never visible — is
// source.ErrNotFound: possession of a candidate is never a guarantee the
// message still resolves for this principal.
func (s *Source) Fetch(ctx context.Context, ref source.Ref, opts source.FetchOptions) (source.Fetched, error) {
	if ref.ExternalID == "" {
		return source.Fetched{}, source.ErrNotFound
	}
	resp, err := s.client.executeTool(ctx, slugFetchByID, s.request(map[string]any{
		"message_id": ref.ExternalID,
		"format":     "full",
	}))
	if err != nil {
		return source.Fetched{}, err
	}
	if !resp.Successful || len(resp.Data) == 0 {
		return source.Fetched{}, source.ErrNotFound
	}

	body := firstString(resp.Data, "messageText", "message_text", "body", "text", "snippet")
	subject := firstString(resp.Data, "subject", "Subject")
	// An envelope with neither a body nor a subject is not a message we
	// actually received; treat it as absent rather than store an empty artifact.
	if body == "" && subject == "" {
		return source.Fetched{}, source.ErrNotFound
	}
	if opts.MaxBytes > 0 && int64(len(body)) > opts.MaxBytes {
		return source.Fetched{}, source.ErrTooLarge
	}

	p := &artifact.Pending{
		Kind:      artifact.KindEmailMessage,
		MediaType: "text/plain; charset=utf-8",
		Filename:  subject,
		Source: artifact.Source{
			SourceInstanceID: ref.SourceInstanceID,
			ExternalID:       ref.ExternalID,
			URI:              messageURI(ref.ExternalID),
			Security:         s.security(),
		},
		Content: artifact.FromBytes([]byte(body)),
	}
	if opts.WantText {
		p.Text = body
	}
	return source.Fetched{Ref: ref, Pending: p}, nil
}

// request wraps the tool arguments with the delegated principal's identity so
// Composio runs the call against that connected account's own authorization.
func (s *Source) request(args map[string]any) executeRequest {
	return executeRequest{
		UserID:             s.user,
		ConnectedAccountID: s.account,
		Arguments:          args,
	}
}

// security is the label the source attaches to every message it yields. Mail is
// confidential by default; the source records that here, and the runtime joins
// it into anything derived from the message and can never lower it.
func (s *Source) security() artifact.SourceSecurity {
	return artifact.SourceSecurity{
		Classification: artifact.ClassificationConfidential,
		AccessedAs:     s.account,
	}
}

// buildQuery renders the effective request as a Gmail search string: the free
// text, then the scope labels as label:/-label: terms, then the date window as
// after:/before: unix seconds. A scope key other than "label" is refused so a
// scope the mailbox cannot honor fails closed rather than running unnarrowed.
func (s *Source) buildQuery(req source.SearchRequest) (string, error) {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(req.Query))

	for k, labels := range req.Scope.Include {
		if k != scopeKeyLabel {
			return "", source.ErrScope
		}
		for _, l := range labels {
			b.WriteString(" label:")
			b.WriteString(l)
		}
	}
	for k, labels := range req.Scope.Exclude {
		if k != scopeKeyLabel {
			return "", source.ErrScope
		}
		for _, l := range labels {
			b.WriteString(" -label:")
			b.WriteString(l)
		}
	}
	if req.After != nil {
		b.WriteString(" after:")
		b.WriteString(strconv.FormatInt(req.After.Unix(), 10))
	}
	if req.Before != nil {
		b.WriteString(" before:")
		b.WriteString(strconv.FormatInt(req.Before.Unix(), 10))
	}
	return strings.TrimSpace(b.String()), nil
}

func messageURI(id string) string { return "gmail://message/" + id }

// firstString returns the first key that holds a non-empty string. Composio's
// Gmail tool output drifts in spelling across tool versions (messageId vs id,
// messageText vs body), so the adapter reads a small set of aliases defensively
// rather than binding to one.
func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// epochMillis reads a millisecond epoch (Gmail's internalDate) from the first
// matching key, accepting either a JSON number or a numeric string, and returns
// nil when none is present or parseable — a message with no readable date is
// dated by the runtime, never guessed here.
func epochMillis(m map[string]any, keys ...string) *time.Time {
	for _, k := range keys {
		ms, ok := asInt64(m[k])
		if !ok {
			continue
		}
		t := time.UnixMilli(ms).UTC()
		return &t
	}
	return nil
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// asList normalizes Composio's message collection, which a tool version may
// return as a bare array or wrapped under a "messages"/"data" key.
func asList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case map[string]any:
		if inner, ok := x["messages"].([]any); ok {
			return inner
		}
		if inner, ok := x["data"].([]any); ok {
			return inner
		}
	}
	return nil
}

func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
