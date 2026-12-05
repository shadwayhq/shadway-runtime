package replies

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeLinks struct {
	answered []shadway.AskAnswer
	from     []string
	auth     []bool
}

func (f *fakeLinks) ReplyTarget(_ context.Context, address string) (storage.DecisionLink, shadway.Ask, error) {
	if address != "q-abc@reply.example.com" {
		return storage.DecisionLink{}, shadway.Ask{}, service.ErrLinkNotFound
	}
	return storage.DecisionLink{ApprovalID: "apr_1", RecipientEmail: "greta@northwind.com"}, shadway.Ask{
		Headline: "Will it arrive by Oct 17?",
		Choices:  []shadway.AskChoice{{ID: "1", Label: "Yes"}, {ID: "2", Label: "No, later"}},
	}, nil
}

func (f *fakeLinks) AnswerByReply(_ context.Context, _ storage.DecisionLink, from string, auth bool, a shadway.AskAnswer) (storage.Approval, error) {
	f.answered, f.from, f.auth = append(f.answered, a), append(f.from, from), append(f.auth, auth)
	return storage.Approval{ID: "apr_1", Status: "approved"}, nil
}

const testSecret = "whsec_c2VjcmV0LWtleS1mb3ItdGVzdHM="

func signed(t *testing.T, body string, at time.Time) *http.Request {
	t.Helper()
	key, _ := base64.StdEncoding.DecodeString("c2VjcmV0LWtleS1mb3ItdGVzdHM=")
	stamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("msg_1." + stamp + "." + body))
	req := httptest.NewRequest(http.MethodPost, "/ingress/replies", bytes.NewBufferString(body))
	req.Header.Set("svix-id", "msg_1")
	req.Header.Set("svix-timestamp", stamp)
	req.Header.Set("svix-signature", "v1,bm90LWl0 v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return req
}

func TestReplyAnswersItsQuestion(t *testing.T) {
	now := time.Now()
	links := &fakeLinks{}
	fetched := 0
	h := &Handler{
		Secret: testSecret, Links: links, Now: func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Fetch: func(context.Context, string) (Received, error) {
			fetched++
			return Received{From: "greta@northwind.com", Text: "2\n\nOn Tue, Oct 14 Shadway wrote:\n> Will it arrive", Authenticated: true}, nil
		},
	}
	body := `{"type":"email.received","data":{"email_id":"em_1","from":"greta@northwind.com","to":["someone@else.com","q-abc@reply.example.com"]}}`

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signed(t, body, now))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	if fetched != 1 || len(links.answered) != 1 || links.answered[0].ChoiceID != "2" || links.from[0] != "greta@northwind.com" || !links.auth[0] {
		t.Fatalf("fetched %d, answered %+v", fetched, links)
	}

	// A forged or replayed delivery answers nothing.
	for name, req := range map[string]*http.Request{
		"unsigned": httptest.NewRequest(http.MethodPost, "/ingress/replies", bytes.NewBufferString(body)),
		"stale":    signed(t, body, now.Add(-time.Hour)),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", name, rec.Code)
		}
	}
	tampered := signed(t, body, now)
	tampered.Body = io.NopCloser(bytes.NewBufferString(body + " "))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tampered)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered: status = %d, want 401", rec.Code)
	}
	if len(links.answered) != 1 {
		t.Fatal("a rejected delivery answered")
	}
}
