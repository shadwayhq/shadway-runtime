package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Where a person's photo came from.
const (
	PhotoSourceUpload  = "upload"
	PhotoSourceGmail   = "gmail"
	PhotoSourceOutlook = "outlook"
)

const (
	// PhotoMaxBytes bounds a photo. The dashboard shrinks a photo before it
	// uploads it, so a real one is far smaller; the bound keeps a hand-made
	// request from parking megabytes per person in the bucket.
	PhotoMaxBytes = 2 << 20
	// photoLinkTTL is how long a photo link works. Long enough that a page
	// left open keeps its pictures, short enough that a link copied out of
	// the workspace soon stops working.
	photoLinkTTL = time.Hour
)

// photoTypes are the image types a photo may be, sniffed from its bytes
// rather than trusted from the upload's declared type.
var photoTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true}

var (
	// ErrPhotosUnavailable is a deployment with no object store to keep
	// photos in.
	ErrPhotosUnavailable = errors.New("service: photos unavailable")
	// ErrPhotoInvalid is a photo that is too large or not an image.
	ErrPhotoInvalid = errors.New("service: photo invalid")
)

// PersonView is a person as the API shows them.
type PersonView struct {
	UserID      string
	Name        string
	PhotoURL    string
	PhotoSource string
}

// People is the workspace's people and their photos. Photos live in the
// object store under keys Shadway owns, so they do not depend on Clerk.
type People struct {
	store   *storage.Store
	objects objectstore.Store
}

// NewPeople builds the people use-cases. objects may be nil: people are then
// listed without photos and setting one reports ErrPhotosUnavailable.
func NewPeople(store *storage.Store, objects objectstore.Store) *People {
	return &People{store: store, objects: objects}
}

// PeoplePage is one page of the workspace's people.
type PeoplePage struct {
	People     []PersonView
	HasMore    bool
	NextCursor string
}

// List returns a page of the people signed in to the workspace, with signed
// photo links. after is the previous page's NextCursor.
func (s *People) List(ctx context.Context, orgID, after string, limit int) (PeoplePage, error) {
	members, more, err := s.store.Members(ctx, orgID, after, limit)
	if err != nil {
		return PeoplePage{}, err
	}
	page := PeoplePage{People: make([]PersonView, 0, len(members)), HasMore: more}
	for _, m := range members {
		v, err := s.view(ctx, m)
		if err != nil {
			return PeoplePage{}, err
		}
		page.People = append(page.People, v)
	}
	if more {
		page.NextCursor = members[len(members)-1].ActorID
	}
	return page, nil
}

// Person returns one person in the workspace by sign-in user id.
func (s *People) Person(ctx context.Context, orgID, userID string) (PersonView, error) {
	m, err := s.store.MemberByUser(ctx, orgID, userID)
	if err != nil {
		return PersonView{}, err
	}
	return s.view(ctx, m)
}

func (s *People) view(ctx context.Context, m storage.Member) (PersonView, error) {
	v := PersonView{UserID: m.UserID, Name: m.Name}
	if m.Photo == nil || s.objects == nil {
		return v, nil
	}
	link, err := s.objects.SignedURL(ctx, m.Photo.ObjectKey, photoLinkTTL, "")
	if err != nil {
		return PersonView{}, fmt.Errorf("service: sign photo link: %w", err)
	}
	v.PhotoURL, v.PhotoSource = link, m.Photo.Source
	return v, nil
}

// SetPhoto stores a photo for a person, identified by their actor. A mailbox
// photo never replaces one the person uploaded; it reports saved false then.
func (s *People) SetPhoto(ctx context.Context, orgID, actorID, source string, photo []byte) (saved bool, err error) {
	if s.objects == nil {
		return false, ErrPhotosUnavailable
	}
	if len(photo) == 0 || len(photo) > PhotoMaxBytes {
		return false, fmt.Errorf("%w: a photo must be at most 2 MB", ErrPhotoInvalid)
	}
	contentType := http.DetectContentType(photo)
	if !photoTypes[contentType] {
		return false, fmt.Errorf("%w: a photo must be a JPEG, PNG, WebP or GIF image", ErrPhotoInvalid)
	}
	// A fresh key per photo keeps a link already handed out pointing at the
	// picture it was signed for.
	key := fmt.Sprintf("people/%s/%s/%s", orgID, actorID, ids.New("pho"))
	if err := s.objects.Put(ctx, key, bytes.NewReader(photo), int64(len(photo)), contentType); err != nil {
		return false, fmt.Errorf("service: store photo: %w", err)
	}
	saved, replaced, err := s.store.SetPersonPhoto(ctx, storage.NewPersonPhoto{
		OrgID: orgID, ActorID: actorID, ObjectKey: key, ContentType: contentType, Size: len(photo), Source: source,
	})
	if err != nil || !saved {
		// Nothing points at the new object. A failed delete only leaves
		// unreferenced bytes behind, so it does not mask the outcome.
		_ = s.objects.Delete(ctx, key)
		return false, err
	}
	if replaced != "" {
		_ = s.objects.Delete(ctx, replaced)
	}
	return true, nil
}

// RemovePhoto deletes a person's photo. Removing a photo they do not have
// changes nothing.
func (s *People) RemovePhoto(ctx context.Context, actorID string) error {
	key, err := s.store.DeletePersonPhoto(ctx, actorID)
	if err != nil {
		return err
	}
	if key != "" && s.objects != nil {
		_ = s.objects.Delete(ctx, key)
	}
	return nil
}

// ImportMailboxPhoto keeps the photo read from a person's connected mailbox,
// unless they uploaded their own. userID is the person who connected it.
func (s *People) ImportMailboxPhoto(ctx context.Context, orgID, userID, source string, photo []byte) error {
	actorID, err := s.store.PersonActor(ctx, orgID, userID)
	if err != nil {
		return err
	}
	_, err = s.SetPhoto(ctx, orgID, actorID, source, photo)
	return err
}
