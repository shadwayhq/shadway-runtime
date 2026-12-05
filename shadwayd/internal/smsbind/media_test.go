package smsbind

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMediaFetcher(t *testing.T) {
	image := []byte("\x89PNG fake image bytes")
	sum := sha256.Sum256(image)
	digest := hex.EncodeToString(sum[:])
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(image)
		case "/huge":
			_, _ = w.Write(make([]byte, maxMediaBytes+1))
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.CheckRedirect = NewMediaFetcher("").http.CheckRedirect
	f := &MediaFetcher{http: client}
	ctx := context.Background()

	body, contentType, err := f.Fetch(ctx, srv.URL+"/ok", digest)
	if err != nil || string(body) != string(image) || contentType != "image/png" {
		t.Fatalf("fetch = %q %q %v", body, contentType, err)
	}
	cases := map[string]struct{ url, sha string }{
		"digest mismatch": {url: srv.URL + "/ok", sha: "00"},
		"too large":       {url: srv.URL + "/huge"},
		"redirect":        {url: srv.URL + "/redirect"},
		"not found":       {url: srv.URL + "/missing"},
		"plain http":      {url: "http://example.com/a.png"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := f.Fetch(ctx, tc.url, tc.sha); err == nil {
				t.Errorf("Fetch(%s) succeeded", tc.url)
			}
		})
	}
}

func TestMediaKeyGoesOnlyToTelnyx(t *testing.T) {
	cases := map[string]bool{
		"media.telnyx.com": true, "api.telnyx.com": true, "telnyx.com": true,
		"evil.com": false, "telnyx.com.evil.com": false, "nottelnyx.com": false,
	}
	for host, want := range cases {
		if got := telnyxHost(host); got != want {
			t.Errorf("telnyxHost(%q) = %v, want %v", host, got, want)
		}
	}
}
