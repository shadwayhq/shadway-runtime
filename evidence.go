package shadway

import (
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
)

// EvidenceRef is a located span of an artifact that backs a claim, in the
// form the planner, the resolver, and the ledger pass around. It carries
// enough to cite and to judge the span and never the span's full bytes:
// Excerpt is capped so a reference stays small in state and in prompts, and
// the artifact store serves the full text on demand.
//
// Quality is runtime-computed and Security is copied from the artifact. The
// model can propose which evidence supports which claim; it cannot change
// either of these.
type EvidenceRef struct {
	ID         string            `json:"id"`
	ArtifactID string            `json:"artifact_id"`
	Locator    artifact.Locator  `json:"locator"`
	Quality    epistemic.Quality `json:"quality"`
	// Security is the artifact's source security, carried so a label can be
	// computed for anything that cites this evidence.
	Security artifact.SourceSecurity `json:"security"`
	Title    string                  `json:"title,omitempty"`
	// SourceURI is the artifact's display locator, never a credentialed URL.
	SourceURI   string    `json:"source_uri,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	RetrievedAt time.Time `json:"retrieved_at"`
	// Excerpt is at most MaxEvidenceExcerptRunes runes of the span.
	Excerpt string `json:"excerpt,omitempty"`
	// CounterpartyID is set when the evidence is a statement by a known
	// counterparty.
	CounterpartyID string `json:"counterparty_id,omitempty"`
	// OriginGroup identifies the independent origin of the evidence. Two
	// pieces of evidence with the same origin group corroborate nothing about
	// each other: two pages quoting one press release, or two emails from one
	// person, are one origin. The runtime computes it.
	OriginGroup string `json:"origin_group,omitempty"`
}

// MaxEvidenceExcerptRunes bounds EvidenceRef.Excerpt.
const MaxEvidenceExcerptRunes = 200
