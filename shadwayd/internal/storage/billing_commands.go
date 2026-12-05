package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

var ErrBillingCommandConflict = errors.New("storage: billing command identity reused with different request")

// sandboxAnchor is a verified person's permanent Sandbox record: when they
// first activated Sandbox, and which organization received the promotional
// credit. orgID is empty for anchors recorded before it was tracked.
type sandboxAnchor struct {
	activation time.Time
	orgID      string
}

func sandboxActivationInTx(ctx context.Context, q *sqlcgen.Queries, owner string, _ json.RawMessage) (time.Time, error) {
	anchor, err := sandboxAnchorInTx(ctx, q, owner, "")
	return anchor.activation, err
}

// sandboxAnchorInTx claims or reads the owner's anchor. On first claim the
// anchor binds orgID (which may be empty when no organization is known).
func sandboxAnchorInTx(ctx context.Context, q *sqlcgen.Queries, owner, orgID string) (sandboxAnchor, error) {
	payload, err := json.Marshal(struct {
		Owner string `json:"owner_hash"`
	}{Owner: owner})
	if err != nil {
		return sandboxAnchor{}, err
	}
	row, fresh, err := claimBillingCommand(ctx, q, "", "sandbox_activation", owner, payload)
	if err != nil {
		return sandboxAnchor{}, err
	}
	type anchorResult struct {
		Activation time.Time `json:"activation"`
		OrgID      string    `json:"org_id,omitempty"`
	}
	if !fresh && row.State == "succeeded" {
		var result anchorResult
		if err := json.Unmarshal(row.Result, &result); err != nil {
			return sandboxAnchor{}, fmt.Errorf("storage: decode sandbox anchor: %w", err)
		}
		return sandboxAnchor{activation: result.Activation.UTC(), orgID: result.OrgID}, nil
	}
	anchor := sandboxAnchor{activation: row.CreatedAt.UTC(), orgID: orgID}
	result, err := json.Marshal(anchorResult{Activation: anchor.activation, OrgID: orgID})
	if err != nil {
		return sandboxAnchor{}, err
	}
	if err := q.CompleteLocalBillingCommand(ctx, sqlcgen.CompleteLocalBillingCommandParams{ID: row.ID, Result: result}); err != nil {
		return sandboxAnchor{}, err
	}
	return anchor, nil
}

func sandboxOwnerHash(verifiedOwnerID string) string {
	digest := sha256.Sum256([]byte(verifiedOwnerID))
	return hex.EncodeToString(digest[:])
}

func claimBillingCommand(ctx context.Context, q *sqlcgen.Queries, orgID, kind, key string, payload json.RawMessage) (sqlcgen.BillingCommand, bool, error) {
	if kind == "" || key == "" || !json.Valid(payload) {
		return sqlcgen.BillingCommand{}, false, errors.New("storage: invalid billing command")
	}
	canonical, err := canonicalJSON(payload)
	if err != nil {
		return sqlcgen.BillingCommand{}, false, err
	}
	id := billingCommandID(orgID, kind, key)
	hash, err := billingRequestHash(payload)
	if err != nil {
		return sqlcgen.BillingCommand{}, false, err
	}
	if err := q.LockBillingCommand(ctx, id); err != nil {
		return sqlcgen.BillingCommand{}, false, err
	}
	n, err := q.InsertBillingCommand(ctx, sqlcgen.InsertBillingCommandParams{ID: id, OrgID: strPtr(orgID), Kind: kind, RequestHash: hash, Request: canonical})
	if err != nil {
		return sqlcgen.BillingCommand{}, false, err
	}
	row, err := q.GetBillingCommand(ctx, id)
	if err != nil {
		return sqlcgen.BillingCommand{}, false, err
	}
	if row.RequestHash != hash {
		return sqlcgen.BillingCommand{}, false, ErrBillingCommandConflict
	}
	return row, n == 1, nil
}

// billingCommandID derives a stable, opaque identity from the tenant, kind and
// caller key, so a retried request finds its original command.
func billingCommandID(orgID, kind, key string) string {
	identity, _ := json.Marshal([]string{orgID, kind, key})
	digest := sha256.Sum256(identity)
	return "bc_" + hex.EncodeToString(digest[:])
}

// billingRequestHash fingerprints a request independent of object key order,
// without converting decimal numbers to floats.
func billingRequestHash(payload json.RawMessage) (string, error) {
	canonical, err := canonicalJSON(payload)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), nil
}

func canonicalJSON(payload json.RawMessage) ([]byte, error) {
	var object any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	return json.Marshal(object)
}
