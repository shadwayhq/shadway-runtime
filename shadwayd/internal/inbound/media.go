package inbound

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// MediaFetcher downloads an MMS attachment. *smsbind.MediaFetcher satisfies it.
type MediaFetcher interface {
	Fetch(ctx context.Context, url, sha256 string) ([]byte, string, error)
}

// storedMedia is one attachment as the webhook edge recorded it.
type storedMedia struct {
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
}

// mediaArtifacts downloads a message's attachments as pending artifacts for
// the job it reaches. A failed download drops that attachment rather than
// the text: the text still reaches the job, and the conversation keeps the
// vendor URL while it lasts.
func mediaArtifacts(ctx context.Context, fetcher MediaFetcher, msg storage.ConversationMessage, now time.Time, log *slog.Logger) []artifact.Pending {
	if fetcher == nil || len(msg.Media) == 0 {
		return nil
	}
	var media []storedMedia
	if err := json.Unmarshal(msg.Media, &media); err != nil {
		log.Warn("inbound: decode media", "message", msg.ID, "err", err)
		return nil
	}
	var out []artifact.Pending
	for i, m := range media {
		body, contentType, err := fetcher.Fetch(ctx, m.URL, m.SHA256)
		if err != nil {
			log.Warn("inbound: fetch media", "message", msg.ID, "index", i, "err", err)
			continue
		}
		if contentType == "" {
			contentType = m.ContentType
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		kind := artifact.KindOther
		if strings.HasPrefix(contentType, "image/") {
			kind = artifact.KindImage
		}
		ref := msg.ProviderMessageID + "/media/" + strconv.Itoa(i)
		out = append(out, artifact.Pending{
			Kind: kind, MediaType: contentType, Filename: "mms-" + strconv.Itoa(i+1),
			Source: artifact.Source{
				SourceInstanceID: "sms", ExternalID: ref, URI: "sms://message/" + ref, RetrievedAt: now,
				// Sent by someone outside the workspace to a workspace number:
				// the same default as any other inbound message content.
				Security: artifact.SourceSecurity{Classification: artifact.ClassificationConfidential},
			},
			Content: artifact.FromBytes(body),
		})
	}
	return out
}
