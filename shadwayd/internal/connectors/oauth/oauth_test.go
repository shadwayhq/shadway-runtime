package oauth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

func TestStateSigning(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	state, nonce, err := NewState(key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SignedNonce(key, state)
	if err != nil || got != nonce {
		t.Fatalf("SignedNonce = %q, %v", got, err)
	}
	for _, forged := range []string{nonce, nonce + ".AAAA", "x." + strings.SplitN(state, ".", 2)[1], ""} {
		if _, err := SignedNonce(key, forged); err == nil {
			t.Errorf("forged state %q accepted", forged)
		}
	}
	if _, err := SignedNonce([]byte("another-key-another-key-another-k"), state); err == nil {
		t.Error("state signed with another key accepted")
	}
}

func TestAuthCodeURLCarriesPKCE(t *testing.T) {
	verifier, challenge, err := PKCE()
	if err != nil || Challenge(verifier) != challenge {
		t.Fatal("challenge mismatch")
	}
	cfg := Config{ClientID: "cid", AuthorizeURL: "https://auth.example/authorize?x=1", RedirectURL: "https://api/cb", Scopes: []string{"a", "b"}, AuthParams: map[string]string{"prompt": "consent"}}
	raw, err := cfg.AuthCodeURL("st", challenge)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	q := u.Query()
	for k, want := range map[string]string{"x": "1", "client_id": "cid", "scope": "a b", "state": "st", "code_challenge": challenge, "code_challenge_method": "S256", "prompt": "consent", "response_type": "code", "redirect_uri": "https://api/cb"} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
}

func TestExchangeAndRefresh(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code_verifier") != "ver" || r.Form.Get("client_secret") != "sec" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_request"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"at1","refresh_token":"rt1","expires_in":3600,"scope":"a b","token_type":"Bearer"}`))
		case "refresh_token":
			if r.Form.Get("refresh_token") == "dead" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"rt dead echo"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"at2","expires_in":60}`))
		}
	}))
	defer srv.Close()
	cfg := Config{ClientID: "cid", ClientSecret: "sec", TokenURL: srv.URL, RedirectURL: "https://api/cb"}
	tok, err := cfg.Exchange(context.Background(), srv.Client(), "code", "ver", now)
	if err != nil || tok.AccessToken != "at1" || tok.RefreshToken != "rt1" || !tok.Expiry.Equal(now.Add(time.Hour)) || len(tok.Scopes) != 2 {
		t.Fatalf("exchange: %+v %v", tok.Scopes, err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", tok, tok, tok), "at1") {
		t.Error("token rendered its secret")
	}
	refreshed, err := cfg.Refresh(context.Background(), srv.Client(), "rt1", now)
	if err != nil || refreshed.AccessToken != "at2" || refreshed.RefreshToken != "rt1" {
		t.Fatalf("refresh keeps the old refresh token when none is returned: %v", err)
	}
	_, err = cfg.Refresh(context.Background(), srv.Client(), "dead", now)
	if connectors.CodeOf(err) != connectors.CodeRejected || strings.Contains(err.Error(), "echo") {
		t.Fatalf("dead refresh: %v", err)
	}
}

type fakeSource struct {
	tokens      []string
	invalidated atomic.Int32
}

func (f *fakeSource) Token(context.Context) (string, error) {
	return f.tokens[min(int(f.invalidated.Load()), len(f.tokens)-1)], nil
}
func (f *fakeSource) Invalidate(context.Context, string) { f.invalidated.Add(1) }

func TestTransportRefreshesOnceOn401(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(strings.Builder)
		_, _ = fmt.Fprint(buf, r.Header.Get("Authorization"))
		bodies = append(bodies, buf.String())
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	src := &fakeSource{tokens: []string{"stale", "fresh"}}
	client := &http.Client{Transport: &Transport{Source: src, Base: srv.Client().Transport}}
	resp, err := client.Post(srv.URL, "application/json", strings.NewReader(`{"a":1}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()
	if len(bodies) != 2 || src.invalidated.Load() != 1 {
		t.Fatalf("calls=%v invalidated=%d", bodies, src.invalidated.Load())
	}
}

func TestIDClaims(t *testing.T) {
	// header.payload.signature with payload {"email":"a@b.c","tid":"t1"}
	token := "e30.eyJlbWFpbCI6ImFAYi5jIiwidGlkIjoidDEifQ.sig"
	claims := IDClaims(token)
	if claims["email"] != "a@b.c" || claims["tid"] != "t1" {
		t.Fatalf("claims = %v", claims)
	}
	if IDClaims("garbage") != nil {
		t.Error("garbage must yield nil")
	}
}
