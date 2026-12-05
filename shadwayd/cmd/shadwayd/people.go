package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	clerkauth "github.com/shadwayhq/shadway-runtime/shadwayd/auth/clerk"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/app"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailboxphoto"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

// backfillPersonRow is one person's outcome in a people backfill report.
type backfillPersonRow struct {
	OrgID   string `json:"org_id,omitempty"`
	ActorID string `json:"actor_id,omitempty"`
	UserID  string `json:"user_id"`
	Action  string `json:"action"`
	Name    string `json:"name,omitempty"`
	Source  string `json:"source,omitempty"`
	Error   string `json:"error,omitempty"`
}

// runPeople administers how people are shown:
//
//	shadwayd people backfill-names [--apply]
//	shadwayd people backfill-photos [--apply]
//
// backfill-names names every person whose name is still their Clerk user id,
// which admission stored before it read names from Clerk. Each gets their
// Clerk name, or their verified email when they set none.
//
// backfill-photos reads the photo of everyone who connected a mailbox before
// Shadway read photos on connect, unless they already have one.
//
// Admission and mailbox connects keep both current from then on, so each runs
// once per environment. Both are dry runs unless --apply is given; either way
// they print one row per person.
func runPeople(args []string) error {
	if len(args) == 0 {
		return errors.New("people: a subcommand is required (backfill-names, backfill-photos)")
	}
	flags := flag.NewFlagSet("people "+args[0], flag.ContinueOnError)
	apply := flags.Bool("apply", false, "make the changes; without it the command only reports")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	dsn := os.Getenv("SHADWAYD_APP_DATABASE_URL")
	if dsn == "" {
		return errors.New("people: SHADWAYD_APP_DATABASE_URL is required")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("people: open store: %w", err)
	}
	defer store.Close()
	switch args[0] {
	case "backfill-names":
		return backfillNames(ctx, store, *apply)
	case "backfill-photos":
		return backfillPhotos(ctx, store, *apply)
	default:
		return fmt.Errorf("people: unknown subcommand %q (want: backfill-names, backfill-photos)", args[0])
	}
}

func backfillNames(ctx context.Context, store *storage.Store, apply bool) error {
	secret := os.Getenv("SHADWAYD_CLERK_SECRET_KEY")
	if secret == "" {
		return errors.New("people: SHADWAYD_CLERK_SECRET_KEY is required")
	}
	people, err := store.UnnamedPeople(ctx, "clerk")
	if err != nil {
		return fmt.Errorf("people: list unnamed people: %w", err)
	}
	out := json.NewEncoder(os.Stdout)
	failed := 0
	for _, p := range people {
		row := backfillPersonRow{ActorID: p.ActorID, UserID: p.UserID, Action: "would_rename"}
		name, err := clerkName(ctx, secret, p.UserID)
		switch {
		case err != nil:
			row.Action, row.Error = "failed", err.Error()
			failed++
		case name == "":
			row.Action = "skipped_no_name"
		case apply:
			row.Name = name
			if err := store.RenamePerson(ctx, p.ActorID, name); err != nil {
				row.Action, row.Error = "failed", err.Error()
				failed++
			} else {
				row.Action = "renamed"
			}
		default:
			row.Name = name
		}
		if err := out.Encode(row); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("people: %d of %d people failed", failed, len(people))
	}
	return nil
}

// clerkName is the name admission would store: the person's Clerk name, else
// their verified email. A person with neither keeps their user id.
func clerkName(ctx context.Context, secret, userID string) (string, error) {
	name, err := clerkauth.FullName(ctx, secret, userID)
	if err != nil {
		return "", fmt.Errorf("read name: %w", err)
	}
	if name != "" {
		return name, nil
	}
	email, err := clerkauth.VerifiedPrimaryEmail(ctx, secret, userID)
	if err != nil && !errors.Is(err, sessionauth.ErrEmailUnverified) {
		return "", fmt.Errorf("read email: %w", err)
	}
	return email, nil
}

func backfillPhotos(ctx context.Context, store *storage.Store, apply bool) error {
	key := os.Getenv("SHADWAYD_COMPOSIO_API_KEY")
	if key == "" {
		return errors.New("people: SHADWAYD_COMPOSIO_API_KEY is required")
	}
	objects, err := app.BuildObjectStore(config.Config{
		ObjectStoreEndpoint:  strings.TrimSpace(os.Getenv("SHADWAYD_OBJECT_STORE_ENDPOINT")),
		ObjectStoreBucket:    strings.TrimSpace(os.Getenv("SHADWAYD_OBJECT_STORE_BUCKET")),
		ObjectStoreRegion:    strings.TrimSpace(os.Getenv("SHADWAYD_OBJECT_STORE_REGION")),
		ObjectStoreAccessKey: os.Getenv("SHADWAYD_OBJECT_STORE_ACCESS_KEY"),
		ObjectStoreSecretKey: os.Getenv("SHADWAYD_OBJECT_STORE_SECRET_KEY"),
	})
	if err != nil {
		return fmt.Errorf("people: %w", err)
	}
	if objects == nil {
		return errors.New("people: SHADWAYD_OBJECT_STORE_ENDPOINT is required")
	}
	people := service.NewPeople(store, objects)
	reader := mailboxphoto.Reader{APIKey: key}
	mailboxes, err := store.ConnectedMailboxes(ctx)
	if err != nil {
		return fmt.Errorf("people: list mailboxes: %w", err)
	}
	out := json.NewEncoder(os.Stdout)
	failed := 0
	for _, m := range mailboxes {
		row := backfillPersonRow{OrgID: m.OrgID, UserID: m.ConnectedBy, Source: m.Toolkit, Action: "would_import"}
		if err := backfillPhoto(ctx, store, people, reader, m, apply, &row); err != nil {
			row.Action, row.Error = "failed", err.Error()
			failed++
		}
		if err := out.Encode(row); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("people: %d of %d mailboxes failed", failed, len(mailboxes))
	}
	return nil
}

func backfillPhoto(ctx context.Context, store *storage.Store, people *service.People, reader mailboxphoto.Reader, m storage.ConnectedMailbox, apply bool, row *backfillPersonRow) error {
	actorID, err := store.PersonActor(ctx, m.OrgID, m.ConnectedBy)
	if errors.Is(err, storage.ErrNotFound) {
		row.Action = "skipped_not_member"
		return nil
	}
	if err != nil {
		return err
	}
	row.ActorID = actorID
	if has, err := store.HasPersonPhoto(ctx, actorID); err != nil || has {
		row.Action = "skipped_has_photo"
		return err
	}
	photo, err := reader.Read(ctx, m.Toolkit, m.ConnectionID)
	if errors.Is(err, mailboxphoto.ErrNoPhoto) {
		row.Action = "skipped_no_photo"
		return nil
	}
	if err != nil || !apply {
		return err
	}
	if _, err := people.SetPhoto(ctx, m.OrgID, actorID, m.Toolkit, photo); err != nil {
		return err
	}
	row.Action = "imported"
	return nil
}
