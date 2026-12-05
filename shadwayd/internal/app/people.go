package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailboxbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailboxphoto"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// mailboxPhotoTimeout bounds the photo read so a slow provider holds the
// connection's reconcile only briefly.
const mailboxPhotoTimeout = 20 * time.Second

// buildPeople builds the people service over the object store, or without
// photos when none is configured.
func buildPeople(cfg config.Config, store *storage.Store) (*service.People, error) {
	objects, err := BuildObjectStore(cfg)
	if err != nil {
		return nil, err
	}
	return service.NewPeople(store, objects), nil
}

// mailboxPhotoImporter gives a person the photo from the mailbox they just
// connected. It never fails the connection: a person without a photo is
// shown by their initials, which is where they were before.
func mailboxPhotoImporter(people *service.People, apiKey string, logger *slog.Logger) func(context.Context, mailboxbind.Connected) {
	reader := mailboxphoto.Reader{APIKey: apiKey}
	return func(ctx context.Context, c mailboxbind.Connected) {
		ctx, cancel := context.WithTimeout(ctx, mailboxPhotoTimeout)
		defer cancel()
		photo, err := reader.Read(ctx, c.Toolkit, c.ConnectionID)
		if errors.Is(err, mailboxphoto.ErrNoPhoto) {
			return
		}
		if err == nil {
			err = people.ImportMailboxPhoto(ctx, c.OrgID, c.ConnectedBy, c.Toolkit, photo)
		}
		if err != nil {
			logger.Warn("mailbox.photo_import_failed", "org_id", c.OrgID, "toolkit", c.Toolkit, "error", err)
		}
	}
}
