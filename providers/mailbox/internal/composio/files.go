package composio

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // The vendor keys uploads by MD5 for dedupe; it is not a security boundary.
	"encoding/hex"
	"fmt"
	"io"
	"net/http"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// uploadRequest asks the backend for a presigned slot for one tool input
// file. The backend never receives the bytes through its API: they go
// straight to the slot, and the tool input names the stored key.
type uploadRequest struct {
	ToolkitSlug string `json:"toolkit_slug"`
	ToolSlug    string `json:"tool_slug"`
	Filename    string `json:"filename"`
	Mimetype    string `json:"mimetype"`
	MD5         string `json:"md5"`
}

type uploadSlot struct {
	Key          string `json:"key"`
	PresignedURL string `json:"new_presigned_url"`
}

// fileInput is the shape a tool's file parameter takes once uploaded.
type fileInput struct {
	Name     string `json:"name"`
	Mimetype string `json:"mimetype"`
	S3Key    string `json:"s3key"`
}

// uploadFiles stores each file for one tool call and returns the tool's file
// inputs. Any failure is mail.ErrAttachment: nothing was sent.
func (c *Client) uploadFiles(ctx context.Context, toolkit, slug string, files []mail.File) ([]fileInput, error) {
	out := make([]fileInput, 0, len(files))
	for _, f := range files {
		mediaType := f.MediaType
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		sum := md5.Sum(f.Content) //nolint:gosec // see import
		var slot uploadSlot
		if err := c.post(ctx, "/files/upload/request", uploadRequest{
			ToolkitSlug: toolkit, ToolSlug: slug, Filename: f.Name, Mimetype: mediaType, MD5: hex.EncodeToString(sum[:]),
		}, &slot); err != nil {
			return nil, fmt.Errorf("%w: request upload for %s: %v", mail.ErrAttachment, f.Name, err)
		}
		if slot.Key == "" || slot.PresignedURL == "" {
			return nil, fmt.Errorf("%w: no upload slot for %s", mail.ErrAttachment, f.Name)
		}
		if err := c.put(ctx, slot.PresignedURL, mediaType, f.Content); err != nil {
			return nil, fmt.Errorf("%w: upload %s: %v", mail.ErrAttachment, f.Name, err)
		}
		out = append(out, fileInput{Name: f.Name, Mimetype: mediaType, S3Key: slot.Key})
	}
	return out, nil
}

// put sends bytes to a presigned URL. The URL carries its own authorization,
// so the API key never goes with it.
func (c *Client) put(ctx context.Context, url, mediaType string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mediaType)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("status %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	return nil
}

// attach adds a message's files to a tool call's arguments.
func (c *Client) attach(ctx context.Context, toolkit, slug string, files []mail.File, args map[string]any) error {
	if len(files) == 0 {
		return nil
	}
	inputs, err := c.uploadFiles(ctx, toolkit, slug, files)
	if err != nil {
		return err
	}
	if len(inputs) == 1 {
		args["attachment"] = inputs[0]
		return nil
	}
	args["attachment"] = inputs
	return nil
}
