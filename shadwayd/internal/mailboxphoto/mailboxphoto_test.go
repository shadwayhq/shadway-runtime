package mailboxphoto

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// jpeg is the smallest prefix http.DetectContentType reads as a JPEG.
var jpeg = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00rest")

func proxyServer(t *testing.T, status int, data any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "key" {
			t.Errorf("api key = %q", r.Header.Get("x-api-key"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOutlookPhoto(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		data    any
		want    []byte
		wantErr error
	}{
		{name: "base64", status: 200, data: base64.StdEncoding.EncodeToString(jpeg), want: jpeg},
		{name: "no photo", status: 404, data: map[string]any{"error": map[string]any{"code": "ImageNotFound"}}, wantErr: ErrNoPhoto},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := proxyServer(t, tc.status, tc.data)
			got, err := Reader{APIKey: "key", BaseURL: srv.URL}.Read(context.Background(), "outlook", "ca_1")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || string(got) != string(tc.want) {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestOutlookRefusesNonImage(t *testing.T) {
	srv := proxyServer(t, 200, "<html>not a photo</html>")
	if _, err := (Reader{APIKey: "key", BaseURL: srv.URL}).Read(context.Background(), "outlook", "ca_1"); err == nil {
		t.Fatal("read a page as a photo")
	}
}

func TestGmailSkipsGoogleDefaultLetter(t *testing.T) {
	srv := proxyServer(t, 200, map[string]any{"photos": []any{
		map[string]any{"url": "https://lh3.googleusercontent.com/a/x=s100", "default": true, "metadata": map[string]any{"primary": true}},
	}})
	if _, err := (Reader{APIKey: "key", BaseURL: srv.URL}).Read(context.Background(), "gmail", "ca_1"); !errors.Is(err, ErrNoPhoto) {
		t.Fatalf("err = %v, want ErrNoPhoto", err)
	}
}

func TestGooglePhotoLink(t *testing.T) {
	cases := []struct {
		link    string
		want    string
		wantErr bool
	}{
		{link: "https://lh3.googleusercontent.com/a/ACg8=s100", want: "https://lh3.googleusercontent.com/a/ACg8=s512-c"},
		{link: "https://lh3.googleusercontent.com/a/ACg8", want: "https://lh3.googleusercontent.com/a/ACg8"},
		{link: "https://evil.example.com/a.jpg", wantErr: true},
		{link: "http://lh3.googleusercontent.com/a/x", wantErr: true},
		{link: "https://googleusercontent.com.evil.example/a", wantErr: true},
	}
	for _, tc := range cases {
		got, err := googlePhotoLink(tc.link)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("googlePhotoLink(%q) = %q, %v", tc.link, got, err)
		}
	}
}
