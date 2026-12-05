package handlers

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListPeople serves every member: anywhere the dashboard names someone, it
// shows their photo.
func (s *Server) ListPeople(ctx context.Context, req gen.ListPeopleRequestObject) (gen.ListPeopleResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.people == nil {
		return nil, peopleUnavailable()
	}
	page, err := s.people.List(ctx, p.OrgID, derefStr(req.Params.After), resolveLimit(req.Params.Limit))
	if err != nil {
		return nil, err
	}
	data := make([]gen.Person, len(page.People))
	for i, v := range page.People {
		data[i] = personView(v)
	}
	return gen.ListPeople200JSONResponse{
		PersonListResponseJSONResponse: gen.PersonListResponseJSONResponse{
			Body: gen.PersonList{Object: gen.PersonListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
		},
	}, nil
}

// SetMyPhoto sets the caller's own photo. Anyone may set their own; no one
// sets another person's.
func (s *Server) SetMyPhoto(ctx context.Context, req gen.SetMyPhotoRequestObject) (gen.SetMyPhotoResponseObject, error) {
	p, err := photoPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if s.people == nil {
		return nil, peopleUnavailable()
	}
	photo, err := readPhoto(req)
	if err != nil {
		return nil, err
	}
	if _, err := s.people.SetPhoto(ctx, p.OrgID, p.ActorID, service.PhotoSourceUpload, photo); err != nil {
		return nil, photoError(err)
	}
	v, err := s.people.Person(ctx, p.OrgID, p.HumanUserID)
	if err != nil {
		return nil, photoError(err)
	}
	return gen.SetMyPhoto200JSONResponse{PersonResponseJSONResponse: gen.PersonResponseJSONResponse{Body: personView(v)}}, nil
}

// DeleteMyPhoto removes the caller's own photo.
func (s *Server) DeleteMyPhoto(ctx context.Context, _ gen.DeleteMyPhotoRequestObject) (gen.DeleteMyPhotoResponseObject, error) {
	p, err := photoPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if s.people == nil {
		return nil, peopleUnavailable()
	}
	if err := s.people.RemovePhoto(ctx, p.ActorID); err != nil {
		return nil, err
	}
	v, err := s.people.Person(ctx, p.OrgID, p.HumanUserID)
	if err != nil {
		return nil, photoError(err)
	}
	return gen.DeleteMyPhoto200JSONResponse{PersonResponseJSONResponse: gen.PersonResponseJSONResponse{Body: personView(v)}}, nil
}

// photoPrincipal is the caller as a person. An API key acts as the workspace,
// not as anyone, so it has no photo to set.
func photoPrincipal(ctx context.Context) (reqctx.Principal, error) {
	p, err := principal(ctx)
	if err != nil {
		return p, err
	}
	if p.HumanUserID == "" {
		return p, apierror.New(apierror.CodeAuthorityLimitExceeded, "Only a person signed in to the dashboard can set their photo.")
	}
	return p, nil
}

// readPhoto reads the file part, reading at most one byte past the limit so
// an oversized photo is refused without holding all of it.
func readPhoto(req gen.SetMyPhotoRequestObject) ([]byte, error) {
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A multipart body with a file is required.")
	}
	for {
		part, err := req.Body.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "A photo file is required.").WithParam("file")
		}
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidRequest, "The multipart body is malformed.")
		}
		if part.FormName() != "file" {
			part.Close()
			continue
		}
		photo, err := io.ReadAll(io.LimitReader(part, service.PhotoMaxBytes+1))
		part.Close()
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidRequest, "The photo could not be read.")
		}
		return photo, nil
	}
}

func personView(v service.PersonView) gen.Person {
	out := gen.Person{Object: gen.PersonObjectPerson, User: v.UserID, Name: v.Name}
	if v.PhotoURL != "" {
		out.PhotoUrl = &v.PhotoURL
		source := gen.PersonPhotoSource(v.PhotoSource)
		out.PhotoSource = &source
	}
	return out
}

func peopleUnavailable() error {
	return apierror.New(apierror.CodeCapabilityUnavailable, "People are not available on this deployment.")
}

// photoError maps photo use-case failures to the error catalog.
func photoError(err error) error {
	switch {
	case errors.Is(err, service.ErrPhotosUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Photo storage is not configured for this deployment.")
	case errors.Is(err, service.ErrPhotoInvalid):
		return apierror.New(apierror.CodeInvalidParameter, strings.TrimPrefix(err.Error(), service.ErrPhotoInvalid.Error()+": ")+".").WithParam("file")
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "You are not a member of this workspace.")
	default:
		return err
	}
}
