package smsbind

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxMediaBytes bounds one MMS attachment. Carriers cap MMS well below this;
// anything larger is not a real attachment and is not downloaded.
const maxMediaBytes = 10 << 20

// MediaFetcher downloads MMS attachments while the vendor's URLs are live.
// Telnyx media URLs expire after 30 days, so bytes a job may need later are
// copied into the artifact store when the text reaches a job.
type MediaFetcher struct {
	http   *http.Client
	apiKey string
}

// NewMediaFetcher returns a fetcher with a bounded timeout. It follows no
// redirects: a media URL that redirects is not where the webhook said the
// bytes were. Telnyx serves media only to the account's API key, which is
// sent to Telnyx hosts and nowhere else.
func NewMediaFetcher(apiKey string) *MediaFetcher {
	return &MediaFetcher{apiKey: apiKey, http: &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// telnyxHost reports whether a host is Telnyx's own, the only hosts the API
// key may be sent to.
func telnyxHost(host string) bool {
	return host == "telnyx.com" || strings.HasSuffix(host, ".telnyx.com")
}

// Fetch downloads one attachment and checks it against the webhook's digest
// when one was given. The URL came from a signed Telnyx delivery, but it is
// still restricted to https.
func (f *MediaFetcher) Fetch(ctx context.Context, rawURL, wantSHA256 string) ([]byte, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, "", errors.New("smsbind: media url must be https")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	if f.apiKey != "" && telnyxHost(u.Hostname()) {
		req.Header.Set("Authorization", "Bearer "+f.apiKey)
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("smsbind: fetch media: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("smsbind: fetch media: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMediaBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("smsbind: read media: %w", err)
	}
	if len(body) > maxMediaBytes {
		return nil, "", errors.New("smsbind: media exceeds size limit")
	}
	if wantSHA256 != "" {
		sum := sha256.Sum256(body)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), wantSHA256) {
			return nil, "", errors.New("smsbind: media digest mismatch")
		}
	}
	return body, resp.Header.Get("Content-Type"), nil
}
