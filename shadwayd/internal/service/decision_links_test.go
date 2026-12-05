package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeMembers map[string]bool

func (f fakeMembers) IsMember(_ context.Context, _, userID string) (bool, error) {
	return f[userID], nil
}

// TestAnswerLinkAnswersAsItsRecipient walks a link from the email to the
// answer: issuing twice gives one token, opening never answers, answering
// settles the question as the link's person, and a stranger's or leaver's
// link cannot.
func TestAnswerLinkAnswersAsItsRecipient(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	userID := "user_" + strings.ToLower(actorID)
	if _, err := dbtest.Pool(t).Exec(ctx,
		`insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk', $1, $2, $3)`,
		userID, orgID, actorID); err != nil {
		t.Fatal(err)
	}
	mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "book the interviews"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	id, err := runtimeadapt.NewAsker(store).Ask(ctx, agent.AskRequest{
		TaskID: mandate.ID, Key: "ask:" + mandate.ID + ":0:0", RequestedAt: now, ExpiresAt: now.Add(time.Hour),
		Ask: shadway.Ask{Headline: "Book Oct 20?", Choices: []shadway.AskChoice{{Label: "Offer Thursday"}, {Label: "Book Oct 20"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	approval, err := store.GetApproval(ctx, id, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}

	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	approvals := service.NewApprovals(store, cipher, fixedClock{t: now.Add(time.Minute)}, new(fakeApprovalWaker), nil, nil)
	links := service.NewDecisionLinks(store, cipher, approvals, fakeMembers{userID: true}, "reply.example.com")

	issued, err := links.Issue(ctx, approval, service.LinkRecipient{UserID: userID, Email: "owner@example.com"}, storage.LinkChannelEmail)
	if err != nil {
		t.Fatal(err)
	}
	again, err := links.Issue(ctx, approval, service.LinkRecipient{UserID: userID, Email: "owner@example.com"}, storage.LinkChannelEmail)
	if err != nil || again != issued {
		t.Fatalf("reissue = %+v, %v; want the same link", again, err)
	}
	if !strings.HasPrefix(issued.ReplyAddress, "q-") || !strings.HasSuffix(issued.ReplyAddress, "@reply.example.com") {
		t.Fatalf("reply address = %q", issued.ReplyAddress)
	}
	token := issued.Token

	opened, err := links.Open(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Approval.Status != "pending" || opened.Approval.Kind != storage.ApprovalKindDecision {
		t.Fatalf("opening changed the question: %+v", opened.Approval)
	}

	if _, err := links.Open(ctx, token+"x"); !errors.Is(err, service.ErrLinkNotFound) {
		t.Fatalf("forged token = %v, want not found", err)
	}
	gone := service.NewDecisionLinks(store, cipher, approvals, fakeMembers{}, "reply.example.com")
	if _, err := gone.Answer(ctx, token, shadway.AskAnswer{ChoiceID: "1", Channel: "link"}); !errors.Is(err, service.ErrLinkRecipientLeft) {
		t.Fatalf("leaver's answer = %v, want refused", err)
	}

	won, err := links.Answer(ctx, token, shadway.AskAnswer{ChoiceID: "2", Channel: "link"})
	if err != nil {
		t.Fatal(err)
	}
	var answer shadway.AskAnswer
	if err := json.Unmarshal(won.Answer, &answer); err != nil {
		t.Fatal(err)
	}
	if won.Status != "approved" || answer.Channel != "link" || answer.AnsweredBy != actorID || answer.ChoiceID != "2" {
		t.Fatalf("answer = %+v (%s)", answer, won.Status)
	}
	link, err := store.GetDecisionLink(ctx, hash(token))
	if err != nil || link.AnsweredAt == nil || link.OpenedAt == nil {
		t.Fatalf("link = %+v, %v; want opened and answered", link, err)
	}
}

func hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// TestOutsideQuestionAnswersByReply puts a question to someone outside the
// workspace and answers it the way they would: a reply from their address
// that passed DMARC. A reply from anyone else, or one that failed DMARC,
// answers nothing.
func TestOutsideQuestionAnswersByReply(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "get the laptops delivered"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	id, err := runtimeadapt.NewAsker(store).Ask(ctx, agent.AskRequest{
		TaskID: mandate.ID, Key: "ask:" + mandate.ID + ":0:0", RequestedAt: now, ExpiresAt: now.Add(time.Hour),
		Ask: shadway.Ask{
			Headline: "Can you confirm 20 laptops arrive by Oct 17?",
			Choices:  []shadway.AskChoice{{Label: "Yes, by Oct 17"}, {Label: "No, it will be later"}},
			To:       &shadway.AskRecipient{Email: "Greta@Northwind.com", Name: "Greta"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	approval, err := store.GetApproval(ctx, id, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	approvals := service.NewApprovals(store, cipher, fixedClock{t: now.Add(time.Minute)}, new(fakeApprovalWaker), nil, nil)
	links := service.NewDecisionLinks(store, cipher, approvals, fakeMembers{}, "reply.example.com")

	issued, err := links.Issue(ctx, approval, service.LinkRecipient{Email: "greta@northwind.com"}, storage.LinkChannelEmail)
	if err != nil {
		t.Fatal(err)
	}
	link, q, err := links.ReplyTarget(ctx, strings.ToUpper(issued.ReplyAddress))
	if err != nil {
		t.Fatal(err)
	}
	if q.To == nil || q.To.Email != "greta@northwind.com" || !link.Outside() {
		t.Fatalf("target = %+v / %+v", link, q.To)
	}
	if _, _, err := links.ReplyTarget(ctx, "q-aaaaaaaaaaaaaaaaaaaa@reply.example.com"); !errors.Is(err, service.ErrLinkNotFound) {
		t.Fatalf("unknown reply address = %v", err)
	}

	answer := shadway.AskAnswer{ChoiceID: "2"}
	if _, err := links.AnswerByReply(ctx, link, "mallory@evil.com", true, answer); !errors.Is(err, service.ErrReplyNotFromRecipient) {
		t.Fatalf("someone else's reply = %v", err)
	}
	if _, err := links.AnswerByReply(ctx, link, "greta@northwind.com", false, answer); !errors.Is(err, service.ErrReplyNotFromRecipient) {
		t.Fatalf("an unauthenticated reply = %v", err)
	}
	won, err := links.AnswerByReply(ctx, link, "GRETA@northwind.com", true, answer)
	if err != nil {
		t.Fatal(err)
	}
	var got shadway.AskAnswer
	if err := json.Unmarshal(won.Answer, &got); err != nil {
		t.Fatal(err)
	}
	if won.Status != "approved" || got.ChoiceID != "2" || got.Channel != "email" || got.AnsweredBy != "email:greta@northwind.com" {
		t.Fatalf("answer = %+v (%s)", got, won.Status)
	}
	opened, err := links.Open(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Link.AnsweredAt == nil {
		t.Fatal("the link that answered was not stamped")
	}
}
