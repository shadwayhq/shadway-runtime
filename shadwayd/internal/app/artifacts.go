package app

import (
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/epistemic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/s3"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// BuildArtifactStore assembles the artifact store over the configured object
// store. It returns nil when SHADWAYD_OBJECT_STORE_ENDPOINT is unset: the
// executor, the ingress recorder, and the API then refuse every artifact
// operation with a stable code instead of failing at startup, so a deployment
// with no bucket still serves every capability that fetches nothing. The
// serving path and the operator CLI both call this so they build the same
// store.
func BuildArtifactStore(cfg config.Config, store *storage.Store, clock shadway.Clock) (*artifactstore.Store, error) {
	objects, err := BuildObjectStore(cfg)
	if err != nil || objects == nil {
		return nil, err
	}
	// Zero config values mean "default"; config.Load sets the same defaults,
	// and a Config built in code gets them here.
	storeCfg := artifactstore.Config{
		MaxBytes: cfg.ArtifactMaxBytes, MaxInlineTextBytes: cfg.ArtifactTextMaxBytes, SignedURLTTL: cfg.ArtifactSignedURLTTL,
	}
	if storeCfg.MaxBytes == 0 {
		storeCfg.MaxBytes = 100 << 20
	}
	if storeCfg.MaxInlineTextBytes == 0 {
		storeCfg.MaxInlineTextBytes = 512 << 10
	}
	if storeCfg.SignedURLTTL == 0 {
		storeCfg.SignedURLTTL = 10 * time.Minute
	}
	as, err := artifactstore.New(artifactstore.Deps{DB: store, Objects: objects, Clock: clock}, storeCfg)
	if err != nil {
		return nil, fmt.Errorf("app: build artifact store: %w", err)
	}
	return as, nil
}

// BuildObjectStore builds the bucket client artifacts, people's photos and call
// recordings are kept in, each under its own key prefix. It returns nil when SHADWAYD_OBJECT_STORE_ENDPOINT is unset.
func BuildObjectStore(cfg config.Config) (objectstore.Store, error) {
	if cfg.ObjectStoreEndpoint == "" {
		return nil, nil
	}
	objects, err := s3.New(s3.Config{
		Endpoint: cfg.ObjectStoreEndpoint, Bucket: cfg.ObjectStoreBucket, Region: cfg.ObjectStoreRegion,
		AccessKey: cfg.ObjectStoreAccessKey, SecretKey: cfg.ObjectStoreSecretKey,
	})
	if err != nil {
		return nil, fmt.Errorf("app: build object store: %w", err)
	}
	return objects, nil
}

// BuildFramesStore builds the client for the replay frames bucket. It shares
// the object store's endpoint and keys, and returns nil when either the
// endpoint or SHADWAYD_BROWSER_FRAMES_BUCKET is unset, which keeps no frames.
func BuildFramesStore(cfg config.Config) (objectstore.Store, error) {
	if cfg.ObjectStoreEndpoint == "" || cfg.BrowserFramesBucket == "" {
		return nil, nil
	}
	objects, err := s3.New(s3.Config{
		Endpoint: cfg.ObjectStoreEndpoint, Bucket: cfg.BrowserFramesBucket, Region: cfg.ObjectStoreRegion,
		AccessKey: cfg.ObjectStoreAccessKey, SecretKey: cfg.ObjectStoreSecretKey,
	})
	if err != nil {
		return nil, fmt.Errorf("app: build frames store: %w", err)
	}
	return objects, nil
}

// ingestorOrNil converts an absent store to a nil interface. A nil *Store
// assigned to an interface is a non-nil interface holding a nil pointer, and
// the consumers test the interface for nil to learn whether a store exists.
func ingestorOrNil(s *artifactstore.Store) artifactstore.Ingestor {
	if s == nil {
		return nil
	}
	return s
}

// excerpterOrNil is ingestorOrNil for the evidence writer's excerpt port.
func excerpterOrNil(s *artifactstore.Store) epistemic.Excerpter {
	if s == nil {
		return nil
	}
	return s
}
