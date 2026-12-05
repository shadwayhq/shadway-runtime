package service

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// linkTokenPrefix marks an answer-link token, so one pasted in the wrong
// place is recognizable.
const linkTokenPrefix = "dl_"

// replyLocalPrefix starts every reply address's local part: q-<key>@domain.
const replyLocalPrefix = "q-"

// Purposes that keep link MACs apart from every other MAC and from each
// other: a token is never a reply key.
const (
	linkPurpose  = "decision-link"
	replyPurpose = "decision-reply"
)

// replyKeyLen is the reply key's length in base32 characters: 100 bits. A
// reply also has to come from the link's address and pass DMARC, so the key
// only has to be unguessable, not a bearer secret on its own.
const replyKeyLen = 20

// ErrLinkNotFound is a token or reply address the runtime never issued.
var ErrLinkNotFound = errors.New("service: answer link not found")

// ErrLinkRecipientLeft is a link whose person no longer belongs to the
// workspace. Their old email must not keep answering for it.
var ErrLinkRecipientLeft = errors.New("service: the link's recipient left the workspace")

// ErrReplyNotFromRecipient is a reply from an address other than the one the
// question went to, or one that failed sender authentication.
var ErrReplyNotFromRecipient = errors.New("service: the reply did not come from the person asked")

// Members confirms a person still belongs to a workspace.
type Members interface {
	IsMember(ctx context.Context, orgID, userID string) (bool, error)
}

// DecisionLinks issues and redeems answer links: how a person answers a
// question from an email or a text without signing in. A workspace member's
// link answers as them, so the decision's route still decides whether they
// may; an outside person's link answers as their address, for the one
// question it was sent for.
type DecisionLinks struct {
	store       *storage.Store
	cipher      *secrets.Cipher
	approvals   *Approvals
	members     Members
	replyDomain string
	names       func(ctx context.Context, userID string) (string, error)
}

// WithNames sets how an outside page learns the name of the person a
// question is asked for. Without it the page names the workspace.
func (l *DecisionLinks) WithNames(names func(ctx context.Context, userID string) (string, error)) *DecisionLinks {
	l.names = names
	return l
}

// NewDecisionLinks builds the link service. members may be nil on a
// deployment without an identity provider; membership is then not rechecked.
// approvals may be nil where links are only issued (the email dispatcher).
// replyDomain empty issues links without reply addresses.
func NewDecisionLinks(store *storage.Store, cipher *secrets.Cipher, approvals *Approvals, members Members, replyDomain string) *DecisionLinks {
	return &DecisionLinks{store: store, cipher: cipher, approvals: approvals, members: members, replyDomain: strings.ToLower(strings.TrimSpace(replyDomain))}
}

// LinkRecipient is who a link is for: a workspace member (UserID, and Email
// when known, which a reply must come from) or an outside person (Email only).
type LinkRecipient struct {
	UserID string
	Email  string
}

// IssuedLink is a link's token, for the answer page URL, and its reply
// address, for the email's Reply-To ("" without a reply domain).
type IssuedLink struct {
	Token        string
	ReplyAddress string
}

// Issue returns the link for r to answer approval over channel, recording it
// on first use. Both token and reply key are MACs of the decision, recipient
// and channel, so issuing again (a retried email) returns the same link.
func (l *DecisionLinks) Issue(ctx context.Context, approval storage.Approval, r LinkRecipient, channel string) (IssuedLink, error) {
	if approval.Kind != storage.ApprovalKindDecision {
		return IssuedLink{}, errors.New("service: only a decision has answer links")
	}
	r.Email = strings.ToLower(strings.TrimSpace(r.Email))
	link := storage.DecisionLink{
		ApprovalID: approval.ID, OrgID: approval.OrgID, Mode: approval.Mode, Channel: channel,
		RecipientUser: r.UserID, RecipientEmail: r.Email,
	}
	// A member's link is keyed by who they are, an outside person's by their
	// address. A member's key leaves the address out so an address change
	// does not change the link already in their inbox.
	subject := approval.ID + "\x00" + r.UserID + "\x00" + channel
	if r.UserID != "" {
		actor, err := l.store.ActorForUser(ctx, r.UserID, approval.OrgID)
		if err != nil {
			return IssuedLink{}, fmt.Errorf("service: answer link recipient: %w", err)
		}
		link.RecipientActor = actor
	} else {
		if r.Email == "" {
			return IssuedLink{}, errors.New("service: an answer link needs a member or an address")
		}
		subject = approval.ID + "\x00email:" + r.Email + "\x00" + channel
	}
	token := linkTokenPrefix + base64.RawURLEncoding.EncodeToString(l.cipher.MAC(linkPurpose, []byte(subject)))
	link.TokenHash = hashToken(token)
	issued := IssuedLink{Token: token}
	if l.replyDomain != "" {
		key := replyKey(l.cipher.MAC(replyPurpose, []byte(subject)))
		link.ReplyHash = hashToken(key)
		issued.ReplyAddress = replyLocalPrefix + key + "@" + l.replyDomain
	}
	if err := l.store.EnsureDecisionLink(ctx, link); err != nil {
		return IssuedLink{}, err
	}
	return issued, nil
}

// IssueEmailLink returns the link a question email carries for a workspace
// member. Notifications go out for live workspaces only, so it reads the
// live mode.
func (l *DecisionLinks) IssueEmailLink(ctx context.Context, approvalID, orgID, userID, email string) (IssuedLink, error) {
	approval, err := l.store.GetApproval(ctx, approvalID, orgID, "live")
	if err != nil {
		return IssuedLink{}, err
	}
	return l.Issue(ctx, approval, LinkRecipient{UserID: userID, Email: email}, storage.LinkChannelEmail)
}

// IssueOutsideLink returns the link an outside question's email carries.
func (l *DecisionLinks) IssueOutsideLink(ctx context.Context, approvalID, orgID, email string) (IssuedLink, error) {
	approval, err := l.store.GetApproval(ctx, approvalID, orgID, "live")
	if err != nil {
		return IssuedLink{}, err
	}
	return l.Issue(ctx, approval, LinkRecipient{Email: email}, storage.LinkChannelEmail)
}

// IssueLink is the email dispatcher's issuing port: a member's link when
// userID is set, else an outside person's at address. It returns the token
// and the reply address.
func (l *DecisionLinks) IssueLink(ctx context.Context, approvalID, orgID, userID, address string) (string, string, error) {
	var (
		issued IssuedLink
		err    error
	)
	if userID != "" {
		issued, err = l.IssueEmailLink(ctx, approvalID, orgID, userID, address)
	} else {
		issued, err = l.IssueOutsideLink(ctx, approvalID, orgID, address)
	}
	return issued.Token, issued.ReplyAddress, err
}

// LinkedDecision is what an answer link opens: the decision, its workspace,
// and who the link was sent to.
type LinkedDecision struct {
	Link     storage.DecisionLink
	Approval storage.Approval
	// StarterName is who an outside question was asked for.
	StarterName string
}

// Open resolves a token to its decision and stamps the first open. Opening
// never answers: link scanners fetch every URL in an email.
func (l *DecisionLinks) Open(ctx context.Context, token string) (LinkedDecision, error) {
	link, err := l.lookup(ctx, token)
	if err != nil {
		return LinkedDecision{}, err
	}
	approval, err := l.store.GetApproval(ctx, link.ApprovalID, link.OrgID, link.Mode)
	if err != nil {
		return LinkedDecision{}, err
	}
	if link.OpenedAt == nil {
		if err := l.store.MarkDecisionLinkOpened(ctx, link.TokenHash, l.now()); err != nil {
			return LinkedDecision{}, err
		}
	}
	out := LinkedDecision{Link: link, Approval: approval}
	if link.Outside() && l.names != nil {
		user, err := l.store.MandateStarterUser(ctx, approval.MandateID)
		if err != nil {
			return LinkedDecision{}, err
		}
		if user != "" {
			// A name that cannot be looked up right now leaves the page naming
			// the workspace rather than failing it.
			if name, err := l.names(ctx, user); err == nil {
				out.StarterName = name
			}
		}
	}
	return out, nil
}

// Answer settles the link's decision as its recipient, from the link's page.
func (l *DecisionLinks) Answer(ctx context.Context, token string, answer shadway.AskAnswer) (storage.Approval, error) {
	link, err := l.lookup(ctx, token)
	if err != nil {
		return storage.Approval{}, err
	}
	return l.answer(ctx, link, answer)
}

// ReplyTarget resolves a reply address to its link and question, so a reply
// can be read against the question's choices before it answers.
func (l *DecisionLinks) ReplyTarget(ctx context.Context, address string) (storage.DecisionLink, shadway.Ask, error) {
	key, ok := l.replyKeyFrom(address)
	if !ok {
		return storage.DecisionLink{}, shadway.Ask{}, ErrLinkNotFound
	}
	link, err := l.store.GetDecisionLinkByReply(ctx, hashToken(key))
	if errors.Is(err, storage.ErrNotFound) {
		return storage.DecisionLink{}, shadway.Ask{}, ErrLinkNotFound
	}
	if err != nil {
		return storage.DecisionLink{}, shadway.Ask{}, err
	}
	approval, err := l.store.GetApproval(ctx, link.ApprovalID, link.OrgID, link.Mode)
	if err != nil {
		return storage.DecisionLink{}, shadway.Ask{}, err
	}
	q, err := decodePrompt(approval)
	return link, q, err
}

// AnswerByReply settles a decision from a reply to its email. from is the
// reply's sender and authenticated whether it passed DMARC: a reply only
// counts from the address the question went to.
func (l *DecisionLinks) AnswerByReply(ctx context.Context, link storage.DecisionLink, from string, authenticated bool, answer shadway.AskAnswer) (storage.Approval, error) {
	if !authenticated || link.RecipientEmail == "" || !strings.EqualFold(strings.TrimSpace(from), link.RecipientEmail) {
		return storage.Approval{}, ErrReplyNotFromRecipient
	}
	answer.Channel = shadway.AnswerChannelEmail
	return l.answer(ctx, link, answer)
}

func (l *DecisionLinks) answer(ctx context.Context, link storage.DecisionLink, answer shadway.AskAnswer) (storage.Approval, error) {
	if l.approvals == nil {
		return storage.Approval{}, errors.New("service: answer links built without approvals cannot answer")
	}
	decider := Decider{ActorID: link.RecipientActor, UserID: link.RecipientUser}
	if link.Outside() {
		decider = Decider{Email: link.RecipientEmail}
	} else if l.members != nil {
		member, err := l.members.IsMember(ctx, link.OrgID, link.RecipientUser)
		if err != nil {
			return storage.Approval{}, fmt.Errorf("service: check answer link recipient: %w", err)
		}
		if !member {
			return storage.Approval{}, ErrLinkRecipientLeft
		}
	}
	approval, err := l.approvals.AnswerDecision(ctx, link.OrgID, link.Mode, decider, link.ApprovalID, answer)
	if err != nil {
		return storage.Approval{}, err
	}
	// Only the link whose answer won is stamped; a late one stays unstamped.
	if approval.Status == "approved" && answeredBy(approval, decider.label()) {
		if err := l.store.MarkDecisionLinkAnswered(ctx, link.TokenHash, l.now()); err != nil {
			return storage.Approval{}, err
		}
	}
	return approval, nil
}

func (l *DecisionLinks) lookup(ctx context.Context, token string) (storage.DecisionLink, error) {
	if !strings.HasPrefix(token, linkTokenPrefix) || len(token) > 128 {
		return storage.DecisionLink{}, ErrLinkNotFound
	}
	link, err := l.store.GetDecisionLink(ctx, hashToken(token))
	if errors.Is(err, storage.ErrNotFound) {
		return storage.DecisionLink{}, ErrLinkNotFound
	}
	return link, err
}

// replyKeyFrom pulls the key out of q-<key>@<reply domain>, refusing any other
// domain.
func (l *DecisionLinks) replyKeyFrom(address string) (string, bool) {
	address = strings.ToLower(strings.TrimSpace(address))
	local, domain, ok := strings.Cut(address, "@")
	if !ok || l.replyDomain == "" || domain != l.replyDomain {
		return "", false
	}
	key, ok := strings.CutPrefix(local, replyLocalPrefix)
	if !ok || len(key) != replyKeyLen {
		return "", false
	}
	return key, true
}

func (l *DecisionLinks) now() time.Time {
	if l.approvals != nil {
		return l.approvals.clock.Now().UTC()
	}
	return time.Now().UTC()
}

func replyKey(mac []byte) string {
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(mac))[:replyKeyLen]
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// answeredBy reports whether label gave a's winning answer.
func answeredBy(a storage.Approval, label string) bool {
	var answer shadway.AskAnswer
	return json.Unmarshal(a.Answer, &answer) == nil && answer.AnsweredBy == label
}
