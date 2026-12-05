package conformance

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// TestEpistemicReadsConform proves the issue, assertion, and information-need
// reads match the contract, and that a missing record is a clean 404. The
// records are written by the runtime, so the test seeds them through the store
// (there is no public write path) and reads them back through the API.
func TestEpistemicReadsConform(t *testing.T) {
	h := newHarness(t)
	mandateID, _ := h.seedSemanticMandate(t)
	ctx := context.Background()
	at := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)

	issueID := ids.New("iss")
	iss := agent.Issue{ID: issueID, Question: "Do I personally owe the funds?", Class: agent.ClaimContractualTerm, State: agent.IssueResponseReceived}
	if err := h.store.UpsertIssue(ctx, h.orgID, "test", mandateID, "", iss, at); err != nil {
		t.Fatalf("seed issue: %v", err)
	}

	needID := ids.New("ned")
	need := agent.InformationNeed{ID: needID, Question: "Find the withdrawal policy", IssueID: issueID, Disconfirming: true, Status: agent.NeedOpen}
	if err := h.store.UpsertInformationNeed(ctx, h.orgID, "test", mandateID, "", need, at); err != nil {
		t.Fatalf("seed need: %v", err)
	}

	asrID := ids.New("asr")
	a := agent.Assertion{
		ID: asrID, Statement: "No express repayment clause", Class: agent.ClaimContractualTerm,
		Kind: agent.AssertedByModel, Status: agent.StatusEstablished, Supports: []string{ids.New("evd")}, IssueID: issueID, CreatedAt: at,
	}
	if err := h.store.UpsertAssertion(ctx, h.orgID, "test", mandateID, "", a); err != nil {
		t.Fatalf("seed assertion: %v", err)
	}

	t.Run("list issues", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/mandates/"+mandateID+"/issues", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var page struct {
			Data []struct {
				Id    string `json:"id"`
				State string `json:"state"`
			} `json:"data"`
		}
		h.decode(body, &page)
		if len(page.Data) != 1 || page.Data[0].Id != issueID || page.Data[0].State != "response_received" {
			t.Fatalf("issues = %+v; want the seeded issue at response_received", page.Data)
		}
	})

	t.Run("get issue", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/issues/"+issueID, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})

	t.Run("list assertions", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/mandates/"+mandateID+"/assertions", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})

	t.Run("get assertion", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/assertions/"+asrID, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})

	t.Run("get information need", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/information_needs/"+needID, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})

	t.Run("list mandate information needs", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/mandates/"+mandateID+"/information_needs", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var page struct {
			Data []struct {
				Id    string `json:"id"`
				Issue string `json:"issue"`
			} `json:"data"`
		}
		h.decode(body, &page)
		if len(page.Data) != 1 || page.Data[0].Id != needID || page.Data[0].Issue != issueID {
			t.Fatalf("needs = %+v; want the seeded need under its issue", page.Data)
		}
	})

	t.Run("filter needs by issue", func(t *testing.T) {
		// The seeded need's issue matches, so the filtered list still returns it;
		// an unrelated issue id returns an empty page.
		resp, body := h.call(http.MethodGet, "/v1/mandates/"+mandateID+"/information_needs?issue="+ids.New("iss"), h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var page struct {
			Data []json.RawMessage `json:"data"`
		}
		h.decode(body, &page)
		if len(page.Data) != 0 {
			t.Fatalf("needs for an unrelated issue = %d, want 0", len(page.Data))
		}
	})

	t.Run("missing issue is 404", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/issues/"+ids.New("iss"), h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d (body: %s), want 404", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})
}
