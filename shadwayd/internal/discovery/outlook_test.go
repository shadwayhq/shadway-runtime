package discovery

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestComposioOutlookReadsGraph(t *testing.T) {
	var refusedHeaders, sawPrefer bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req proxyRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		q, h := map[string]string{}, map[string]string{}
		for _, p := range req.Parameters {
			if p.Type == "header" {
				h[p.Name] = p.Value
			} else {
				q[p.Name] = p.Value
			}
		}
		reply := func(status int, data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "status": status})
		}
		msg := func(id, folder, from, subject string, headers ...map[string]string) map[string]any {
			m := map[string]any{
				"id": id, "conversationId": "conv-" + id, "subject": subject, "parentFolderId": folder,
				"from":             map[string]any{"emailAddress": map[string]string{"name": "Someone", "address": from}},
				"toRecipients":     []any{map[string]any{"emailAddress": map[string]string{"name": "Dana", "address": "dana@brightbuild.co"}}},
				"receivedDateTime": "2026-10-01T10:00:00Z", "sentDateTime": "2026-10-01T09:59:00Z", "bodyPreview": "Can you send the COI by Friday?",
			}
			if len(headers) > 0 {
				var list []map[string]string
				for k, v := range headers[0] {
					list = append(list, map[string]string{"name": k, "value": v})
				}
				m["internetMessageHeaders"] = list
			}
			return m
		}
		switch e := req.Endpoint; {
		case e == graphAPI:
			reply(200, map[string]string{"mail": "Dana@Brightbuild.co"})
		case strings.HasSuffix(e, "/mailFolders/sentitems") || strings.HasSuffix(e, "/mailFolders/junkemail") || strings.HasSuffix(e, "/mailFolders/deleteditems"):
			reply(200, map[string]string{"id": "folder-" + e[strings.LastIndex(e, "/")+1:]})
		case e == graphAPI+"/messages":
			if strings.Contains(q["$select"], "internetMessageHeaders") {
				refusedHeaders = true
				reply(400, map[string]string{"error": "headers not allowed"})
				return
			}
			if !strings.HasPrefix(q["$filter"], "receivedDateTime ge ") || q["$top"] != "100" {
				t.Errorf("query = %v", q)
			}
			reply(200, map[string]any{
				"value": []any{
					msg("m1", "folder-inbox", "tom@kesslerelectric.com", "COI needed"),
					msg("m2", "folder-junkemail", "spam@deals.biz", "You won"),
				},
				"@odata.nextLink": graphAPI + "/messages?$skiptoken=abc",
			})
		case e == graphAPI+"/messages?$skiptoken=abc":
			reply(200, map[string]any{"value": []any{
				msg("m3", "folder-sentitems", "dana@brightbuild.co", "Re: COI needed"),
				msg("m4", "folder-inbox", "news@trade.org", "Weekly", map[string]string{"List-Unsubscribe": "<mailto:x>"}),
				msg("m5", "folder-deleteditems", "old@x.org", "Gone"),
			}})
		case strings.HasSuffix(e, "/mailFolders/sentitems/messages"):
			sawPrefer = h["Prefer"] == `outlook.body-content-type="text"`
			reply(200, map[string]any{"value": []any{map[string]any{"body": map[string]string{"content": "Thanks\n\nDana Whitfield\nOperations Manager"}}}})
		default:
			reply(404, map[string]string{})
		}
	}))
	defer srv.Close()

	o := &ComposioOutlook{APIKey: "key", BaseURL: srv.URL, ConnectedAccountID: "ca_ms"}
	res, err := readMail(context.Background(), o, readOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Address != "dana@brightbuild.co" {
		t.Errorf("address = %q", res.Address)
	}
	if !refusedHeaders {
		t.Error("the reader never asked for message headers")
	}
	if !sawPrefer || len(res.Signatures) != 1 || !strings.Contains(res.Signatures[0], "Operations Manager") {
		t.Errorf("signatures = %q prefer=%v", res.Signatures, sawPrefer)
	}
	var ids []string
	for _, m := range res.Messages {
		ids = append(ids, m.ID)
	}
	sort.Strings(ids)
	if strings.Join(ids, ",") != "m1,m3,m4" {
		t.Fatalf("messages = %v, want junk and deleted left out", ids)
	}
	for _, m := range res.Messages {
		if m.ID == "m3" && (!m.hasLabel("SENT") || !m.Date.Equal(time.Date(2026, 10, 1, 9, 59, 0, 0, time.UTC))) {
			t.Errorf("sent message = %+v", m)
		}
		if m.ID == "m1" && (m.ThreadID != "conv-m1" || m.From.Email != "tom@kesslerelectric.com" || len(m.To) != 1) {
			t.Errorf("message = %+v", m)
		}
	}
}

// pagedFixture serves a test mailbox the way Graph does, fifty whole
// messages a page, so the paged read can be checked against the same
// analysis the Gmail path produces.
type pagedFixture struct{ *mailbox }

func (p pagedFixture) Page(_ context.Context, _ time.Time, cursor string) ([]Message, string, error) {
	msgs := append([]Message{}, p.messages...)
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].Date.After(msgs[j].Date) })
	start := 0
	if cursor != "" {
		start = len(cursor)
	}
	end := min(start+50, len(msgs))
	next := ""
	if end < len(msgs) {
		next = strings.Repeat("x", end)
	}
	return msgs[start:end], next, nil
}

func (p pagedFixture) SentTexts(_ context.Context, n int) ([]string, error) {
	var out []string
	for _, body := range p.bodies {
		if len(out) == n {
			break
		}
		out = append(out, body)
	}
	return out, nil
}

func TestPagedReadMatchesGmailRead(t *testing.T) {
	box := operationsMailbox()
	paged, err := readMail(context.Background(), pagedFixture{box}, readOptions{})
	if err != nil {
		t.Fatal(err)
	}
	byID := readFixture(t, operationsMailbox())
	if len(paged.Messages) != len(box.messages) || len(paged.Signatures) == 0 {
		t.Fatalf("paged read %d messages, %d signatures", len(paged.Messages), len(paged.Signatures))
	}
	a, b := analyze(paged, fixtureNow), analyze(byID, fixtureNow)
	if len(a.Groups) != 1 || a.Groups[0].Waiting != b.Groups[0].Waiting || len(a.Threads) != len(b.Threads) {
		t.Fatalf("paged analysis %+v differs from %+v", a.Groups, b.Groups)
	}
}
