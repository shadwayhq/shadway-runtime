package handlers

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// GetArtifact reads one artifact within the caller's organization and mode.
func (s *Server) GetArtifact(ctx context.Context, req gen.GetArtifactRequestObject) (gen.GetArtifactResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	view, err := s.artifacts.Artifact(ctx, p.OrgID, p.Mode, req.ArtifactId)
	if err != nil {
		return nil, artifactError(err)
	}
	return gen.GetArtifact200JSONResponse{ArtifactResponseJSONResponse: gen.ArtifactResponseJSONResponse{
		Body: artifactView(view, p.Mode),
	}}, nil
}

// GetArtifactContent redirects to a short-lived signed URL for the bytes.
func (s *Server) GetArtifactContent(ctx context.Context, req gen.GetArtifactContentRequestObject) (gen.GetArtifactContentResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	u, _, err := s.artifacts.ContentURL(ctx, p.OrgID, p.Mode, req.ArtifactId)
	if err != nil {
		return nil, artifactError(err)
	}
	return gen.GetArtifactContent302Response{Headers: gen.GetArtifactContent302ResponseHeaders{
		Location: u, CacheControl: "no-store",
	}}, nil
}

// ListMandateArtifacts returns a page of one mandate's artifacts, newest first.
func (s *Server) ListMandateArtifacts(ctx context.Context, req gen.ListMandateArtifactsRequestObject) (gen.ListMandateArtifactsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.artifacts.ListMandateArtifacts(ctx, p.OrgID, p.Mode, req.MandateId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, artifactError(err)
	}
	data := make([]gen.Artifact, len(page.Artifacts))
	for i, v := range page.Artifacts {
		data[i] = artifactView(v, p.Mode)
	}
	return gen.ListMandateArtifacts200JSONResponse{ArtifactListResponseJSONResponse: gen.ArtifactListResponseJSONResponse{
		Body: gen.ArtifactList{Object: gen.ArtifactListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// UploadMandateArtifact stores a caller-supplied file as an artifact. The
// multipart body is read part by part; the "file" part is streamed to the
// store and never buffered whole. Parts named kind and filename must come
// before file, because the file part is consumed as it is reached.
func (s *Server) UploadMandateArtifact(ctx context.Context, req gen.UploadMandateArtifactRequestObject) (gen.UploadMandateArtifactResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	var up service.Upload
	for {
		part, err := req.Body.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidRequest, "The multipart body is malformed.")
		}
		switch part.FormName() {
		case "kind":
			v, err := readSmallPart(part)
			if err != nil {
				return nil, err
			}
			up.Kind = artifact.Kind(v)
			if !up.Kind.Valid() {
				return nil, apierror.New(apierror.CodeInvalidParameter, "kind is not a known artifact kind.").WithParam("kind")
			}
		case "filename":
			v, err := readSmallPart(part)
			if err != nil {
				return nil, err
			}
			if len(v) > 500 {
				return nil, apierror.New(apierror.CodeInvalidParameter, "filename is too long.").WithParam("filename")
			}
			up.Filename = v
		case "file":
			if up.Filename == "" {
				up.Filename = part.FileName()
			}
			up.MediaType = part.Header.Get("Content-Type")
			if mt, _, err := mime.ParseMediaType(up.MediaType); err == nil {
				up.MediaType = mt
			}
			up.Body = part
			// The file part is consumed by the store; nothing after it is read.
			return s.finishUpload(ctx, p.OrgID, p.Mode, req.MandateId, p.ActorID, up)
		default:
			part.Close()
		}
	}
	return nil, apierror.New(apierror.CodeInvalidParameter, "The multipart body has no file part.").WithParam("file")
}

func (s *Server) finishUpload(ctx context.Context, orgID, mode, mandateID, actorID string, up service.Upload) (gen.UploadMandateArtifactResponseObject, error) {
	view, err := s.artifacts.Upload(ctx, orgID, mode, mandateID, actorID, up)
	if err != nil {
		return nil, artifactError(err)
	}
	return gen.UploadMandateArtifact201JSONResponse{ArtifactResponseJSONResponse: gen.ArtifactResponseJSONResponse{
		Body: artifactView(view, mode),
	}}, nil
}

// readSmallPart reads a text form field of at most 1 KiB.
func readSmallPart(part *multipart.Part) (string, error) {
	defer part.Close()
	b, err := io.ReadAll(io.LimitReader(part, 1<<10+1))
	if err != nil || len(b) > 1<<10 {
		return "", apierror.New(apierror.CodeInvalidParameter, "The form field is too long.").WithParam(part.FormName())
	}
	return string(b), nil
}

// artifactError maps artifact use-case failures to the error catalog.
func artifactError(err error) error {
	switch {
	case errors.Is(err, service.ErrArtifactsUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Artifact storage is not configured for this deployment.")
	case errors.Is(err, storage.ErrNotFound), errors.Is(err, artifact.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such artifact.")
	case errors.Is(err, artifact.ErrTooLarge):
		return apierror.New(apierror.CodeInvalidRequest, "The file exceeds the artifact size ceiling.")
	default:
		return apierror.Internal(err)
	}
}

// artifactView projects an artifact and its representations into the public
// shape. The blob id, object key, task id, and operation id are internal and
// never appear here.
func artifactView(v service.ArtifactView, mode string) gen.Artifact {
	a := v.Artifact
	reps := make([]gen.ArtifactRepresentation, len(v.Representations))
	for i, r := range v.Representations {
		reps[i] = gen.ArtifactRepresentation{
			Id: r.ID, Kind: gen.ArtifactRepresentationKind(r.Kind), MediaType: r.MediaType,
			SizeBytes: r.SizeBytes, Sha256: r.SHA256, Processor: r.Processor, Page: r.Page,
		}
	}
	return gen.Artifact{
		Id:        a.ID,
		Object:    gen.ArtifactObjectArtifact,
		Mandate:   a.MandateID,
		Kind:      gen.ArtifactKind(a.Kind),
		MediaType: a.MediaType,
		Filename:  a.Filename,
		SizeBytes: a.SizeBytes,
		Sha256:    a.SHA256,
		Source: gen.ArtifactSource{
			SourceInstanceId: a.Source.SourceInstanceID, ExternalId: a.Source.ExternalID, Version: a.Source.Version,
			Uri: a.Source.URI, RetrievedAt: a.Source.RetrievedAt.UTC(),
			Classification: gen.ArtifactClassification(a.Source.Security.Classification),
		},
		State:           gen.ArtifactState(a.State),
		Representations: reps,
		CreatedAt:       a.CreatedAt.UTC(),
		Livemode:        mode == "live",
		Metadata:        gen.Metadata{},
	}
}
