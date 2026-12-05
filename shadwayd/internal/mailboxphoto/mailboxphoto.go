// Package mailboxphoto reads a person's profile photo from the mailbox they
// connected, so people are shown with a face without uploading one.
//
// Gmail's photo comes from the Google People API, which answers with a link
// on Google's image host; the bytes are fetched from there. Outlook's comes
// from Microsoft Graph as the image itself. Both calls go through Composio's
// proxy under the connection's own authorization: the managed Gmail and
// Outlook auth configs already grant the profile scopes these need.
package mailboxphoto

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const composioBaseURL = "https://backend.composio.dev/api/v3.1"

// maxPhotoBytes bounds what is read from a provider. It matches the most the
// people service keeps.
const maxPhotoBytes = 2 << 20

// ErrNoPhoto is a mailbox whose owner has no photo of their own: Microsoft
// answered "image not found", or Google has only its generated letter.
var ErrNoPhoto = errors.New("mailboxphoto: no photo")

// Reader reads photos through Composio's proxy.
type Reader struct {
	APIKey string
	// BaseURL and HTTP are overridable for tests.
	BaseURL string
	HTTP    *http.Client
}

// Read returns the photo for a connected mailbox. toolkit is "gmail" or
// "outlook".
func (r Reader) Read(ctx context.Context, toolkit, connectionID string) ([]byte, error) {
	switch toolkit {
	case "gmail":
		return r.gmail(ctx, connectionID)
	case "outlook":
		return r.outlook(ctx, connectionID)
	default:
		return nil, fmt.Errorf("mailboxphoto: toolkit %q has no photo", toolkit)
	}
}

func (r Reader) gmail(ctx context.Context, connectionID string) ([]byte, error) {
	resp, err := r.proxy(ctx, connectionID, "https://people.googleapis.com/v1/people/me", map[string]string{"personFields": "photos"})
	if err != nil {
		return nil, err
	}
	if err := resp.statusError(); err != nil {
		return nil, err
	}
	var me struct {
		Photos []struct {
			URL      string `json:"url"`
			Default  bool   `json:"default"`
			Metadata struct {
				Primary bool `json:"primary"`
			} `json:"metadata"`
		} `json:"photos"`
	}
	if err := json.Unmarshal(resp.Data, &me); err != nil {
		return nil, fmt.Errorf("mailboxphoto: decode google profile: %w", err)
	}
	link := ""
	for _, p := range me.Photos {
		// A default photo is the coloured letter Google draws for people
		// without one; the dashboard draws its own initials instead.
		if p.Default || p.URL == "" {
			continue
		}
		if link == "" || p.Metadata.Primary {
			link = p.URL
		}
	}
	if link == "" {
		return nil, ErrNoPhoto
	}
	link, err = googlePhotoLink(link)
	if err != nil {
		return nil, err
	}
	return r.download(ctx, link)
}

// googleSize is the size suffix Google's image host takes: "=s100" is a 100px
// square. Asking for 512px gives a sharp picture at every size the dashboard
// draws.
var googleSize = regexp.MustCompile(`=s\d+(-c)?$`)

// googlePhotoLink checks the link is on Google's image host, so a profile
// answer can never point the runtime's fetch somewhere else, and asks for a
// size worth keeping.
func googlePhotoLink(link string) (string, error) {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".googleusercontent.com") {
		return "", fmt.Errorf("mailboxphoto: unexpected google photo host")
	}
	if googleSize.MatchString(link) {
		return googleSize.ReplaceAllString(link, "=s512-c"), nil
	}
	return link, nil
}

func (r Reader) download(ctx context.Context, link string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("mailboxphoto: download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mailboxphoto: download: status %d", resp.StatusCode)
	}
	return readLimited(resp.Body)
}

func (r Reader) outlook(ctx context.Context, connectionID string) ([]byte, error) {
	resp, err := r.proxy(ctx, connectionID, "https://graph.microsoft.com/v1.0/me/photos/240x240/$value", nil)
	if err != nil {
		return nil, err
	}
	if resp.Status == http.StatusNotFound {
		return nil, ErrNoPhoto
	}
	if err := resp.statusError(); err != nil {
		return nil, err
	}
	return imageBytes(resp.Data)
}

// imageBytes recovers an image from the proxy's data field. The proxy wraps
// every answer in JSON, and a JSON string cannot carry arbitrary bytes, so a
// binary body is only recoverable when the proxy base64-encodes it.
func imageBytes(data json.RawMessage) ([]byte, error) {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("mailboxphoto: photo is not an image")
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || !strings.HasPrefix(http.DetectContentType(b), "image/") {
		return nil, fmt.Errorf("mailboxphoto: photo is not an image")
	}
	if len(b) > maxPhotoBytes {
		return nil, fmt.Errorf("mailboxphoto: photo is larger than 2 MB")
	}
	return b, nil
}

type proxyResponse struct {
	Data   json.RawMessage `json:"data"`
	Status int             `json:"status"`
}

func (p proxyResponse) statusError() error {
	if p.Status != 0 && p.Status/100 != 2 {
		return fmt.Errorf("mailboxphoto: provider answered %d", p.Status)
	}
	return nil
}

func (r Reader) proxy(ctx context.Context, connectionID, endpoint string, query map[string]string) (proxyResponse, error) {
	type param struct {
		Name  string `json:"name"`
		Value string `json:"value"`
		Type  string `json:"type"`
	}
	body := struct {
		ConnectedAccountID string  `json:"connected_account_id"`
		Endpoint           string  `json:"endpoint"`
		Method             string  `json:"method"`
		Parameters         []param `json:"parameters,omitempty"`
	}{ConnectedAccountID: connectionID, Endpoint: endpoint, Method: http.MethodGet}
	for k, v := range query {
		body.Parameters = append(body.Parameters, param{Name: k, Value: v, Type: "query"})
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return proxyResponse{}, err
	}
	base := r.BaseURL
	if base == "" {
		base = composioBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/tools/execute/proxy", bytes.NewReader(raw))
	if err != nil {
		return proxyResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", r.APIKey)
	resp, err := r.client().Do(req)
	if err != nil {
		return proxyResponse{}, fmt.Errorf("mailboxphoto: proxy: %w", err)
	}
	defer resp.Body.Close()
	// A base64 image is a third larger than the image, plus the envelope.
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4*maxPhotoBytes))
	if err != nil {
		return proxyResponse{}, fmt.Errorf("mailboxphoto: proxy: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return proxyResponse{}, fmt.Errorf("mailboxphoto: proxy answered %d", resp.StatusCode)
	}
	var out proxyResponse
	if err := json.Unmarshal(b, &out); err != nil {
		return proxyResponse{}, fmt.Errorf("mailboxphoto: decode proxy response: %w", err)
	}
	return out, nil
}

func (r Reader) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func readLimited(body io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, maxPhotoBytes+1))
	if err != nil {
		return nil, fmt.Errorf("mailboxphoto: download: %w", err)
	}
	if len(b) > maxPhotoBytes {
		return nil, fmt.Errorf("mailboxphoto: photo is larger than 2 MB")
	}
	return b, nil
}
