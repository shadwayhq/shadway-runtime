// Package memstore is an in-memory objectstore.Store for tests and for
// single-process development where losing artifacts on restart is acceptable.
package memstore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
)

// Store keeps objects in a map. The zero value is not usable; use New.
type Store struct {
	mu      sync.Mutex
	objects map[string][]byte
}

var _ objectstore.Store = (*Store)(nil)

// New returns an empty store.
func New() *Store { return &Store{objects: make(map[string][]byte)} }

// Put stores the body. A short read against the declared size is an error, as
// it would be for a real bucket.
func (s *Store) Put(_ context.Context, key string, r io.Reader, size int64, _ string) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("memstore: read %s: %w", key, err)
	}
	if int64(len(b)) != size {
		return fmt.Errorf("memstore: put %s: declared %d bytes, read %d", key, size, len(b))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = b
	return nil
}

// Get returns a reader over a copy of the object.
func (s *Store) Get(_ context.Context, key string) (objectstore.Object, error) {
	s.mu.Lock()
	b, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		return objectstore.Object{}, objectstore.ErrNotFound
	}
	return objectstore.Object{Body: io.NopCloser(bytes.NewReader(b)), Size: int64(len(b))}, nil
}

// Stat returns the object's size.
func (s *Store) Stat(_ context.Context, key string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	if !ok {
		return 0, objectstore.ErrNotFound
	}
	return int64(len(b)), nil
}

// SignedURL returns a URL nothing serves. It parses as a URL (the key is the
// path, slashes kept) so a handler that emits it as a Location header
// produces a well-formed redirect; tests assert on its shape.
func (s *Store) SignedURL(_ context.Context, key string, ttl time.Duration, filename string) (string, error) {
	q := url.Values{"ttl": {ttl.String()}}
	if filename != "" {
		q.Set("filename", filename)
	}
	u := url.URL{Scheme: "memstore", Host: "local", Path: "/" + key, RawQuery: q.Encode()}
	return u.String(), nil
}

// Delete removes the object; deleting an absent key is not an error.
func (s *Store) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

// Len reports how many objects are held, for tests.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}
