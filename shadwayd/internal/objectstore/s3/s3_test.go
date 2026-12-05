package s3_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/s3"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/s3test"
)

func newStore(t *testing.T) (*s3.Store, *s3test.Server) {
	t.Helper()
	fake := s3test.New("AKIATEST", "secret-key", "eu-west-1")
	t.Cleanup(fake.Close)
	store, err := s3.New(s3.Config{
		Endpoint: fake.URL(), Bucket: "artifacts", Region: "eu-west-1",
		AccessKey: "AKIATEST", SecretKey: "secret-key",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return store, fake
}

// TestRoundTrip proves the client's SigV4 signing is accepted by a verifying
// fake for every verb, including a key with characters that need escaping.
func TestRoundTrip(t *testing.T) {
	store, fake := newStore(t)
	ctx := context.Background()
	key := "orgs/org_1/blobs/sha256/abc def+ghi"
	body := "hello, bucket"

	if err := store.Put(ctx, key, strings.NewReader(body), int64(len(body)), "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, ct, ok := fake.Object("artifacts", key)
	if !ok || string(got) != body || ct != "text/plain" {
		t.Fatalf("stored object = %q/%q/%v", got, ct, ok)
	}

	size, err := store.Stat(ctx, key)
	if err != nil || size != int64(len(body)) {
		t.Fatalf("Stat: %d, %v", size, err)
	}
	obj, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	read, _ := io.ReadAll(obj.Body)
	obj.Body.Close()
	if string(read) != body {
		t.Fatalf("Get body = %q", read)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("Get after delete: %v; want ErrNotFound", err)
	}
	if _, err := store.Stat(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("Stat after delete: %v; want ErrNotFound", err)
	}
}

// TestSignedURL proves a presigned GET is honored by the fake without any
// header, and that the filename becomes the served Content-Disposition.
func TestSignedURL(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	key := "orgs/org_1/blobs/sha256/deadbeef"
	if err := store.Put(ctx, key, strings.NewReader("pdf"), 3, "application/pdf"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	u, err := store.SignedURL(ctx, key, 10*time.Minute, `offer "letter".pdf`)
	if err != nil {
		t.Fatalf("SignedURL: %v", err)
	}
	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET signed url: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET signed url: %d %s", resp.StatusCode, b)
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != `attachment; filename="offer letter.pdf"` {
		t.Fatalf("Content-Disposition = %q", cd)
	}
}

// TestWrongSecretIsRejected proves the fake actually verifies: a client with
// the wrong secret is refused.
func TestWrongSecretIsRejected(t *testing.T) {
	fake := s3test.New("AKIATEST", "secret-key", "eu-west-1")
	defer fake.Close()
	store, err := s3.New(s3.Config{
		Endpoint: fake.URL(), Bucket: "artifacts", Region: "eu-west-1",
		AccessKey: "AKIATEST", SecretKey: "wrong",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = store.Put(context.Background(), "k", strings.NewReader("x"), 1, "")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("Put with wrong secret: %v; want 403", err)
	}
}
