package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Member is someone signed in to a workspace, with their photo's object when
// they have one.
type Member struct {
	UserID  string
	ActorID string
	Name    string
	Photo   *PersonPhoto
}

// PersonPhoto is where a person's photo lives in the object store.
type PersonPhoto struct {
	ObjectKey   string
	ContentType string
	Source      string
	UpdatedAt   time.Time
}

// NewPersonPhoto is a photo already written to the object store, to record
// as a person's.
type NewPersonPhoto struct {
	OrgID       string
	ActorID     string
	ObjectKey   string
	ContentType string
	Size        int
	Source      string
}

// Members lists a page of the people signed in to a workspace, with their
// photos, in actor id order. It reports whether more follow.
func (s *Store) Members(ctx context.Context, orgID, after string, limit int) ([]Member, bool, error) {
	rows, err := s.q.PeopleWithPhotos(ctx, sqlcgen.PeopleWithPhotosParams{OrgID: orgID, After: after, RowLimit: int32(limit + 1)})
	if err != nil {
		return nil, false, fmt.Errorf("storage: members: %w", err)
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	out := make([]Member, len(rows))
	for i, r := range rows {
		out[i] = member(sqlcgen.MemberWithPhotoRow(r))
	}
	return out, more, nil
}

// MemberByUser returns one person in a workspace, or ErrNotFound.
func (s *Store) MemberByUser(ctx context.Context, orgID, userID string) (Member, error) {
	r, err := s.q.MemberWithPhoto(ctx, sqlcgen.MemberWithPhotoParams{OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	if err != nil {
		return Member{}, fmt.Errorf("storage: member: %w", err)
	}
	return member(r), nil
}

func member(r sqlcgen.MemberWithPhotoRow) Member {
	m := Member{UserID: r.UserID, ActorID: r.ActorID, Name: r.DisplayName}
	if r.ObjectKey != nil {
		photo := &PersonPhoto{ObjectKey: *r.ObjectKey, ContentType: deref(r.ContentType), Source: deref(r.Source)}
		if r.PhotoUpdatedAt != nil {
			photo.UpdatedAt = *r.PhotoUpdatedAt
		}
		m.Photo = photo
	}
	return m
}

// PersonActor returns a person's actor in a workspace, or ErrNotFound when
// they have never signed in to it.
func (s *Store) PersonActor(ctx context.Context, orgID, userID string) (string, error) {
	id, err := s.q.PersonActor(ctx, sqlcgen.PersonActorParams{OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: person actor: %w", err)
	}
	return id, nil
}

// SetPersonPhoto records a person's photo. It reports whether the photo was
// saved, which it is not when a mailbox photo would replace an upload, and the
// object key it replaced, which the caller deletes.
func (s *Store) SetPersonPhoto(ctx context.Context, p NewPersonPhoto) (saved bool, replaced string, err error) {
	row, err := s.q.UpsertPersonPhoto(ctx, sqlcgen.UpsertPersonPhotoParams{
		ActorID: p.ActorID, OrgID: p.OrgID, ObjectKey: p.ObjectKey, ContentType: p.ContentType,
		SizeBytes: int32(p.Size), Source: p.Source,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("storage: set person photo: %w", err)
	}
	return true, row.ReplacedKey, nil
}

// HasPersonPhoto reports whether a person has any photo.
func (s *Store) HasPersonPhoto(ctx context.Context, actorID string) (bool, error) {
	_, err := s.q.GetPersonPhoto(ctx, actorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: person photo: %w", err)
	}
	return true, nil
}

// DeletePersonPhoto removes a person's photo and returns its object key, or
// "" when they had none.
func (s *Store) DeletePersonPhoto(ctx context.Context, actorID string) (string, error) {
	key, err := s.q.DeletePersonPhoto(ctx, actorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("storage: delete person photo: %w", err)
	}
	return key, nil
}

// ConnectedMailbox is an active mailbox and the person who connected it.
type ConnectedMailbox struct {
	OrgID        string
	ConnectedBy  string
	Toolkit      string
	ConnectionID string
}

// ConnectedMailboxes lists every active live mailbox that records who
// connected it.
func (s *Store) ConnectedMailboxes(ctx context.Context) ([]ConnectedMailbox, error) {
	rows, err := s.q.ConnectedMailboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage: connected mailboxes: %w", err)
	}
	out := make([]ConnectedMailbox, 0, len(rows))
	for _, r := range rows {
		var attrs struct {
			ConnectedBy  string `json:"connected_by"`
			Toolkit      string `json:"toolkit"`
			ConnectionID string `json:"connection_id"`
		}
		if err := json.Unmarshal(r.Attributes, &attrs); err != nil {
			return nil, fmt.Errorf("storage: connected mailbox attributes: %w", err)
		}
		out = append(out, ConnectedMailbox{OrgID: r.OrgID, ConnectedBy: attrs.ConnectedBy, Toolkit: attrs.Toolkit, ConnectionID: attrs.ConnectionID})
	}
	return out, nil
}
