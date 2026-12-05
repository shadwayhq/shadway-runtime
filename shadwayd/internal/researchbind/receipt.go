package researchbind

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type receiptStore interface {
	ClaimResearchReceipt(context.Context, string, string, []byte) (storage.ProviderReceipt, error)
	CompleteResearchReceipt(context.Context, string, []byte, []byte) error
}

type durableChannel struct {
	channel shadway.Channel
	store   receiptStore
	cipher  *secrets.Cipher
}

var _ shadway.Channel = (*durableChannel)(nil)

type storedResult struct {
	Result    shadway.Result   `json:"result"`
	Artifacts []storedArtifact `json:"artifacts,omitempty"`
}

type storedArtifact struct {
	Kind      artifact.Kind       `json:"kind"`
	MediaType string              `json:"media_type"`
	Filename  string              `json:"filename"`
	Source    artifact.Source     `json:"source"`
	Text      string              `json:"text"`
	Relations []artifact.Relation `json:"relations,omitempty"`
}

func (c *durableChannel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	if ex.IdempotencyKey == "" {
		return shadway.Result{}, errors.New("researchbind: missing execution identity")
	}
	// Only a digest is stored before dispatch; query text and credentials never
	// enter the intent. Provider output is encrypted with tenant-bound context.
	request, err := json.Marshal(struct {
		Action shadway.Action `json:"action"`
		Ref    string         `json:"ref"`
	}{Action: ex.Action, Ref: ex.Credentials.Ref})
	if err != nil {
		return shadway.Result{}, err
	}
	hash := sha256.Sum256(request)
	receipt, err := c.store.ClaimResearchReceipt(ctx, ex.IdempotencyKey, ex.Action.Name, hash[:])
	if err != nil {
		return shadway.Result{}, err
	}
	uncertain := shadway.Result{Err: "research_consumption_uncertain", Indeterminate: true}
	purposeBytes, err := json.Marshal([]string{"research-receipt", receipt.OrgID, receipt.Mode, ex.IdempotencyKey})
	if err != nil {
		return shadway.Result{}, err
	}
	purpose := string(purposeBytes)
	if !receipt.Fresh {
		if len(receipt.Ciphertext) == 0 {
			return uncertain, nil
		}
		raw, err := c.cipher.OpenFor(purpose, receipt.Ciphertext)
		if err != nil {
			return uncertain, nil
		}
		defer clear(raw)
		var saved storedResult
		if err := json.Unmarshal(raw, &saved); err != nil {
			return uncertain, nil
		}
		for _, item := range saved.Artifacts {
			saved.Result.Artifacts = append(saved.Result.Artifacts, artifact.Pending{Kind: item.Kind, MediaType: item.MediaType, Filename: item.Filename, Source: item.Source, Text: item.Text, Relations: item.Relations})
		}
		return saved.Result, nil
	}
	result, err := c.channel.Execute(ctx, ex)
	if err != nil || result.Indeterminate {
		return uncertain, nil
	}
	saved := storedResult{Result: result}
	for _, item := range result.Artifacts {
		// The research provider currently returns bounded text, never a stream.
		// A future binary retrieval path needs durable content storage before replay.
		if item.Content != nil {
			return uncertain, nil
		}
		saved.Artifacts = append(saved.Artifacts, storedArtifact{Kind: item.Kind, MediaType: item.MediaType, Filename: item.Filename, Source: item.Source, Text: item.Text, Relations: item.Relations})
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		return uncertain, nil
	}
	defer clear(raw)
	if len(raw) > 16<<20 {
		return uncertain, nil
	}
	encrypted, err := c.cipher.SealFor(purpose, raw)
	if err != nil {
		return uncertain, nil
	}
	if err := c.store.CompleteResearchReceipt(ctx, ex.IdempotencyKey, hash[:], encrypted); err != nil {
		return uncertain, nil
	}
	return result, nil
}
