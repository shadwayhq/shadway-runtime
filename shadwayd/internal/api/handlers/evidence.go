package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// GetEvidence reads one evidence record within the caller's organization and mode.
func (s *Server) GetEvidence(ctx context.Context, req gen.GetEvidenceRequestObject) (gen.GetEvidenceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	evidence, err := s.evidence.Evidence(ctx, p.OrgID, p.Mode, req.EvidenceId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such evidence.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetEvidence200JSONResponse{EvidenceResponseJSONResponse: gen.EvidenceResponseJSONResponse{
		Body: evidenceView(evidence, p.Mode),
	}}, nil
}

// GetEvidenceContent redirects to a short-lived signed URL for the bytes of
// the artifact the evidence cites.
func (s *Server) GetEvidenceContent(ctx context.Context, req gen.GetEvidenceContentRequestObject) (gen.GetEvidenceContentResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	u, _, err := s.evidence.ContentURL(ctx, p.OrgID, p.Mode, req.EvidenceId)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrArtifactsUnavailable):
			return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Artifact storage is not configured for this deployment.")
		case errors.Is(err, storage.ErrNotFound), errors.Is(err, artifact.ErrNotFound):
			return nil, apierror.New(apierror.CodeResourceMissing, "No such evidence.")
		default:
			return nil, apierror.Internal(err)
		}
	}
	return gen.GetEvidenceContent302Response{Headers: gen.GetEvidenceContent302ResponseHeaders{
		Location: u, CacheControl: "no-store",
	}}, nil
}

// ListMandateEvidence returns a page of one mandate's evidence, newest first.
func (s *Server) ListMandateEvidence(ctx context.Context, req gen.ListMandateEvidenceRequestObject) (gen.ListMandateEvidenceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.evidence.ListMandateEvidence(ctx, p.OrgID, p.Mode, req.MandateId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Evidence, len(page.Evidence))
	for i, e := range page.Evidence {
		data[i] = evidenceView(e, p.Mode)
	}
	return gen.ListMandateEvidence200JSONResponse{EvidenceListResponseJSONResponse: gen.EvidenceListResponseJSONResponse{
		Body: gen.EvidenceList{Object: gen.EvidenceListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// evidenceView projects a stored evidence record into its public shape. The
// internal content_ref never appears here. access_url is null: bytes are
// reached through the content route, which redirects to a URL minted per
// request.
func evidenceView(e storage.Evidence, mode string) gen.Evidence {
	return gen.Evidence{
		Id:              e.ID,
		Object:          gen.EvidenceObjectEvidence,
		Mandate:         e.MandateID,
		Type:            gen.EvidenceType(e.Type),
		Title:           e.Title,
		ContentType:     e.ContentType,
		SizeBytes:       e.SizeBytes,
		Sha256:          e.SHA256,
		Source:          e.Source,
		AccessUrl:       nil,
		AccessExpiresAt: nil,
		Artifact:        e.ArtifactID,
		Representation:  optionalStr(e.RepresentationID),
		Locator:         locatorView(e.Locator),
		Excerpt:         e.Excerpt,
		Quality: gen.EvidenceQuality{
			SourceClass:  gen.EvidenceQualitySourceClass(e.Quality.SourceClass),
			Authenticity: gen.EvidenceQualityAuthenticity(e.Quality.Authenticity),
			Directness:   gen.EvidenceQualityDirectness(e.Quality.Directness),
		},
		Classification: gen.ArtifactClassification(e.Classification),
		CreatedBy:      gen.EvidenceCreatedBy(e.CreatedBy),
		Counterparty:   optionalStr(e.CounterpartyID),
		CreatedAt:      e.CreatedAt.UTC(),
		Livemode:       mode == "live",
		Metadata:       gen.Metadata{},
	}
}

// locatorView projects a locator, emitting only the addressing form it uses.
func locatorView(l artifact.Locator) gen.EvidenceLocator {
	out := gen.EvidenceLocator{ArtifactId: l.ArtifactID, RepresentationId: optionalStr(l.RepresentationID)}
	if l.Page != nil {
		p := *l.Page
		out.Page = &p
	}
	if l.CharEnd > l.CharStart {
		start, end := l.CharStart, l.CharEnd
		out.CharStart, out.CharEnd = &start, &end
	}
	if l.WholeDocument {
		whole := true
		out.WholeDocument = &whole
	}
	if l.Field != "" {
		field := l.Field
		out.Field = &field
	}
	return out
}

func optionalStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
