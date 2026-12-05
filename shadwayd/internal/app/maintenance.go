package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	maintenanceInterval  = time.Hour
	idempotencyRetention = 24 * time.Hour
	orphanGrace          = time.Hour
)

type maintenance struct {
	store     *storage.Store
	protected *protectedstore.Store
	artifacts *artifactstore.Store
	webhooks  func(context.Context) error
	log       *slog.Logger
	stop      chan struct{}
	done      chan struct{}
	started   chan struct{}
	cancel    context.CancelFunc
	startOnce sync.Once
	stopOnce  sync.Once
}

func newMaintenance(store *storage.Store, protected *protectedstore.Store, artifacts *artifactstore.Store, webhooks func(context.Context) error, log *slog.Logger) *maintenance {
	return &maintenance{store: store, protected: protected, artifacts: artifacts, webhooks: webhooks, log: log, stop: make(chan struct{}), done: make(chan struct{}), started: make(chan struct{})}
}

func (m *maintenance) Start() {
	m.startOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		m.cancel = cancel
		close(m.started)
		go m.loop(ctx)
	})
}

func (m *maintenance) Stop() {
	select {
	case <-m.started:
	default:
		return
	}
	m.stopOnce.Do(func() { close(m.stop) })
	m.cancel()
	select {
	case <-m.done:
	default:
		<-m.done
	}
}

func (m *maintenance) loop(ctx context.Context) {
	defer close(m.done)
	m.sweep(ctx)
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.sweep(ctx)
		case <-m.stop:
			return
		}
	}
}

func (m *maintenance) sweep(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	now := time.Now().UTC()
	if err := m.store.PurgeIdempotencyKeys(ctx, now.Add(-idempotencyRetention)); err != nil {
		m.log.Warn("maintenance: purge idempotency keys", "err", err)
	}
	if m.protected != nil {
		if _, err := m.protected.CryptoEraseExpired(ctx, now, 1000); err != nil {
			m.log.Warn("maintenance: erase expired protected data", "err", err)
		}
	}
	if m.artifacts != nil {
		if _, err := m.artifacts.CollectGarbage(ctx, now.Add(-orphanGrace), 1000); err != nil {
			m.log.Warn("maintenance: collect artifact garbage", "err", err)
		}
	}
	if m.webhooks != nil {
		if err := m.webhooks(ctx); err != nil {
			m.log.Warn("maintenance: reconcile provider webhooks", "err", err)
		}
	}
}
