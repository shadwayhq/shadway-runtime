// Package objectstore is the port for the bucket that holds artifact bytes.
//
// The artifact store above it owns identity (hash, dedupe, tenancy); this
// layer only moves bytes under keys it is told. Keeping the surface to
// put/get/sign/delete is what lets Supabase Storage today and any S3-compatible
// bucket tomorrow sit behind the same seam without the artifact store knowing.
package objectstore

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound is returned by Get and Stat when no object holds the key.
var ErrNotFound = errors.New("objectstore: object not found")

// Object is what Get returns: the body and its declared length.
type Object struct {
	Body io.ReadCloser
	Size int64
}

// Store moves bytes under opaque keys. Implementations must be safe for
// concurrent use.
type Store interface {
	// Put writes size bytes from r under key, replacing any existing object.
	// Size must be exact: S3 needs Content-Length up front, which is why the
	// artifact store spools bodies before calling this.
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	Get(ctx context.Context, key string) (Object, error)
	// Stat reports whether key holds an object and how large it is.
	Stat(ctx context.Context, key string) (int64, error)
	// SignedURL mints a read URL that expires after ttl. The URL is handed to a
	// caller and never persisted.
	SignedURL(ctx context.Context, key string, ttl time.Duration, filename string) (string, error)
	Delete(ctx context.Context, key string) error
}
