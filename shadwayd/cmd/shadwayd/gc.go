package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/app"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// runGCBlobs deletes blobs that no artifact or representation references and
// that are older than --older-than. Such blobs exist only when a Put crashed
// between writing the object and inserting the artifact row. The age bound
// keeps an in-flight Put's blob safe.
//
//	shadwayd gc-blobs [--older-than 1h] [--limit 1000]
func runGCBlobs(args []string) error {
	flags := flag.NewFlagSet("gc-blobs", flag.ContinueOnError)
	olderThan := flags.Duration("older-than", time.Hour, "only delete blobs created before now minus this duration")
	limit := flags.Int("limit", 1000, "maximum blobs to delete in this run")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *olderThan < 10*time.Minute {
		return errors.New("gc-blobs: --older-than must be at least 10m so an in-flight upload is never collected")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	store, err := storage.New(ctx, cfg.AppDatabaseURL)
	if err != nil {
		return fmt.Errorf("gc-blobs: open store: %w", err)
	}
	defer store.Close()
	artifacts, err := app.BuildArtifactStore(cfg, store, cliClock{})
	if err != nil {
		return err
	}
	if artifacts == nil {
		return errors.New("gc-blobs: SHADWAYD_OBJECT_STORE_ENDPOINT is not set; there is no object store to collect")
	}
	removed, err := artifacts.CollectGarbage(ctx, time.Now().Add(-*olderThan), int32(*limit))
	if err != nil {
		return fmt.Errorf("gc-blobs: removed %d before failing: %w", removed, err)
	}
	fmt.Printf("shadwayd: removed %d orphaned blobs\n", removed)
	return nil
}
