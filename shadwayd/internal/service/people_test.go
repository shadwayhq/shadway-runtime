package service_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

var (
	pngPhoto  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	jpegPhoto = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00rest")
)

func peopleFixture(t *testing.T) (*service.People, *memstore.Store, storage.FederatedPrincipal, string) {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	store, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	identity := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Team", OrganizationRole: "org:admin"}
	p, err := store.Admit(context.Background(), identity, "Maya Chen", "maya@example.com", nil, "open", "2026-08-12", storage.AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	objects := memstore.New()
	return service.NewPeople(store, objects), objects, p, identity.UserID
}

// TestPeoplePhotos proves a person's own photo shows with a signed link,
// replaces the object it supersedes, outranks a mailbox photo, and goes away
// with its object.
func TestPeoplePhotos(t *testing.T) {
	people, objects, p, userID := peopleFixture(t)
	ctx := context.Background()

	if saved, err := people.SetPhoto(ctx, p.OrgID, p.ActorID, service.PhotoSourceGmail, jpegPhoto); err != nil || !saved {
		t.Fatalf("mailbox photo: saved=%v %v", saved, err)
	}
	if saved, err := people.SetPhoto(ctx, p.OrgID, p.ActorID, service.PhotoSourceUpload, pngPhoto); err != nil || !saved {
		t.Fatalf("upload: saved=%v %v", saved, err)
	}
	if objects.Len() != 1 {
		t.Fatalf("objects = %d, want the replaced photo deleted", objects.Len())
	}
	// Reconnecting a mailbox must not undo a photo the person chose.
	if saved, err := people.SetPhoto(ctx, p.OrgID, p.ActorID, service.PhotoSourceGmail, jpegPhoto); err != nil || saved {
		t.Fatalf("mailbox over upload: saved=%v %v", saved, err)
	}
	if objects.Len() != 1 {
		t.Fatalf("objects = %d, want the refused mailbox photo deleted", objects.Len())
	}
	v, err := people.Person(ctx, p.OrgID, userID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Name != "Maya Chen" || v.PhotoURL == "" || v.PhotoSource != service.PhotoSourceUpload {
		t.Fatalf("person = %+v", v)
	}

	if err := people.RemovePhoto(ctx, p.ActorID); err != nil {
		t.Fatal(err)
	}
	if v, err = people.Person(ctx, p.OrgID, userID); err != nil || v.PhotoURL != "" {
		t.Fatalf("after remove: %+v %v", v, err)
	}
	if objects.Len() != 0 {
		t.Fatalf("objects = %d after remove", objects.Len())
	}
}

func TestPeopleRefusesBadPhotos(t *testing.T) {
	people, _, p, _ := peopleFixture(t)
	cases := map[string][]byte{
		"empty":        nil,
		"not an image": []byte("<svg onload=alert(1)>"),
		"too large":    append(append([]byte{}, jpegPhoto...), make([]byte, service.PhotoMaxBytes)...),
	}
	for name, photo := range cases {
		if _, err := people.SetPhoto(context.Background(), p.OrgID, p.ActorID, service.PhotoSourceUpload, photo); !errors.Is(err, service.ErrPhotoInvalid) {
			t.Errorf("%s: err = %v, want ErrPhotoInvalid", name, err)
		}
	}
}

func TestPeopleWithoutObjectStore(t *testing.T) {
	_, _, p, _ := peopleFixture(t)
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	store, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	people := service.NewPeople(store, nil)
	if _, err := people.SetPhoto(context.Background(), p.OrgID, p.ActorID, service.PhotoSourceUpload, pngPhoto); !errors.Is(err, service.ErrPhotosUnavailable) {
		t.Fatalf("err = %v, want ErrPhotosUnavailable", err)
	}
}

func TestPeoplePages(t *testing.T) {
	people, _, p, owner := peopleFixture(t)
	ctx := context.Background()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	clerkOrg, err := store.ExternalOrganizationID(ctx, "clerk", p.OrgID)
	if err != nil {
		t.Fatal(err)
	}
	member := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: clerkOrg, OrganizationRole: "org:member"}
	if _, err := store.Admit(ctx, member, "Marcus Hill", "marcus@example.com", nil, "open", "2026-08-12", storage.AdmissionGrants{}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	after := ""
	for range 3 {
		page, err := people.List(ctx, p.OrgID, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range page.People {
			seen[v.UserID] = true
		}
		if !page.HasMore {
			break
		}
		after = page.NextCursor
	}
	if len(seen) != 2 || !seen[owner] || !seen[member.UserID] {
		t.Fatalf("paged people = %v", seen)
	}
}
