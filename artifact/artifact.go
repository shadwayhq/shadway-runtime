// Package artifact defines the vocabulary for immutable fetched objects — the
// documents, messages, pages, and attachments a mandate materializes while it
// works — and the store port that keeps them.
//
// It is a leaf: it imports nothing from the rest of the runtime so providers,
// evidence sources, and the control plane can all depend on it without a cycle.
//
// Three things are deliberately kept apart here. An Artifact is the immutable
// object (bytes plus provenance). A Representation is something derived from
// it (extracted text, a page image). Neither is evidence: evidence is a located
// span of an artifact that backs a specific claim, and it lives one layer up.
// Keeping the artifact free of any claim about what it proves is what lets one
// PDF back several assertions with different epistemic weights.
package artifact

import (
	"bytes"
	"errors"
	"io"
	"os"
	"time"
)

// Kind is what an artifact is, at the level a router or a brief cares about.
type Kind string

// Artifact kinds. Other is the honest bucket for a fetched object that fits none
// of the named shapes; it is never a default a producer should reach for.
const (
	KindDocument         Kind = "document"
	KindEmailMessage     Kind = "email_message"
	KindEmailAttachment  Kind = "email_attachment"
	KindWebPage          Kind = "web_page"
	KindChatMessage      Kind = "chat_message"
	KindStructuredRecord Kind = "structured_record"
	KindImage            Kind = "image"
	KindScreenshot       Kind = "screenshot"
	KindTranscript       Kind = "transcript"
	KindOther            Kind = "other"
)

// RepresentationKind is what a derived representation holds.
type RepresentationKind string

// Representation kinds.
const (
	RepresentationExtractedText RepresentationKind = "extracted_text"
	RepresentationMarkdown      RepresentationKind = "markdown"
	RepresentationPageImage     RepresentationKind = "page_image"
	RepresentationHighlights    RepresentationKind = "highlights"
	RepresentationCanonicalJSON RepresentationKind = "canonical_json"
)

// RelationKind is how two artifacts relate.
type RelationKind string

// Relation kinds. Direction reads From → To: an attachment is attachment_of its
// message; extracted text is extracted_from its document.
const (
	RelationAttachmentOf  RelationKind = "attachment_of"
	RelationDerivedFrom   RelationKind = "derived_from"
	RelationVersionOf     RelationKind = "version_of"
	RelationExtractedFrom RelationKind = "extracted_from"
	RelationScreenshotOf  RelationKind = "screenshot_of"
)

// Classification is the confidentiality level a source attached to an object.
// It travels with provenance and is joined into the security label of anything
// an inference derives from the object; the model can never lower it.
type Classification string

// Classifications, least to most sensitive. Ordering matters: Join picks the
// higher of two.
const (
	ClassificationPublic       Classification = "public"
	ClassificationInternal     Classification = "internal"
	ClassificationConfidential Classification = "confidential"
	ClassificationRestricted   Classification = "restricted"
)

// State says whether an artifact's bytes are available. The store writes the
// bytes to the object store before it inserts the artifact row, so every
// artifact the runtime creates is ready. Missing exists only for rows migrated
// from the legacy evidence table whose bytes were never stored.
type State string

// Artifact states.
const (
	StateReady   State = "ready"
	StateMissing State = "missing"
)

// knownKinds is the closed set of valid kinds. Kind.Valid checks against it.
var knownKinds = map[Kind]bool{
	KindDocument: true, KindEmailMessage: true, KindEmailAttachment: true,
	KindWebPage: true, KindChatMessage: true, KindStructuredRecord: true,
	KindImage: true, KindScreenshot: true, KindTranscript: true, KindOther: true,
}

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool { return knownKinds[k] }

var classificationRank = map[Classification]int{
	ClassificationPublic:       1,
	ClassificationInternal:     2,
	ClassificationConfidential: 3,
	ClassificationRestricted:   4,
}

// Valid reports whether c is a known classification.
func (c Classification) Valid() bool { return classificationRank[c] != 0 }

// Join returns the more sensitive of c and other. An unknown classification is
// treated as restricted: an object whose sensitivity cannot be read must not be
// handled as public.
func (c Classification) Join(other Classification) Classification {
	rc, ok := classificationRank[c]
	if !ok {
		return ClassificationRestricted
	}
	ro, ok := classificationRank[other]
	if !ok {
		return ClassificationRestricted
	}
	if ro > rc {
		return other
	}
	return c
}

// SourceSecurity is the security metadata a source attached to a fetched
// object: how confidential it is, who it was shared with, and which principal
// the fetch ran as. Shadway never mirrors a source's ACLs; it records the
// answer the source gave at fetch time and carries it forward.
type SourceSecurity struct {
	Classification Classification `json:"classification"`
	// Audience is the set of principals or groups the source says may see the
	// object, in the source's own vocabulary. Empty means the source did not
	// say, which readers must treat as "not shareable", never as "everyone".
	Audience []string `json:"audience,omitempty"`
	// AccessedAs is the delegated principal the fetch ran under.
	AccessedAs string `json:"accessed_as,omitempty"`
}

// Source is where an artifact came from. SourceInstanceID names the queryable
// body it was fetched from (a mailbox, the public web, a policy corpus);
// ExternalID and Version are the source's own identity for the object, so a
// re-fetch of the same version dedupes rather than duplicates.
type Source struct {
	SourceInstanceID string `json:"source_instance_id"`
	ExternalID       string `json:"external_id,omitempty"`
	Version          string `json:"version,omitempty"`
	// URI is a display/debug locator such as gmail://message/<id> or an https
	// URL. It is never a credentialed URL and never used to re-fetch.
	URI string `json:"uri,omitempty"`
	// RetrievedAt is when the bytes were obtained from the source.
	RetrievedAt time.Time `json:"retrieved_at"`
	// ParentArtifactID links a derived or attached object to its origin (an
	// attachment to its message) at fetch time, before relations exist.
	ParentArtifactID string         `json:"parent_artifact_id,omitempty"`
	Security         SourceSecurity `json:"security"`
}

// Artifact is one immutable fetched object's metadata. The bytes live in the
// blob the store keeps; SHA256 is their identity.
type Artifact struct {
	ID        string    `json:"id"`
	OrgID     string    `json:"org_id"`
	Mode      string    `json:"mode"`
	MandateID string    `json:"mandate_id"`
	TaskID    string    `json:"task_id,omitempty"`
	Kind      Kind      `json:"kind"`
	MediaType string    `json:"media_type"`
	Filename  string    `json:"filename,omitempty"`
	SizeBytes int64     `json:"size_bytes"`
	SHA256    string    `json:"sha256"`
	BlobID    string    `json:"blob_id"`
	Source    Source    `json:"source"`
	State     State     `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

// Representation is something derived from an artifact by a deterministic
// processor. Text is mirrored inline up to the store's inline limit so readers
// can excerpt without a blob round-trip; longer text is truncated inline and
// complete in the blob.
type Representation struct {
	ID         string             `json:"id"`
	ArtifactID string             `json:"artifact_id"`
	Kind       RepresentationKind `json:"kind"`
	MediaType  string             `json:"media_type"`
	BlobID     string             `json:"blob_id,omitempty"`
	SizeBytes  int64              `json:"size_bytes"`
	SHA256     string             `json:"sha256"`
	// Processor names what produced this and at which version, so a changed
	// processor can be told apart from a changed source.
	Processor string `json:"processor"`
	// Page is set when the representation covers one page of a paginated
	// original; nil means the whole artifact.
	Page *int   `json:"page,omitempty"`
	Text string `json:"text,omitempty"`
}

// Relation links two artifacts.
type Relation struct {
	FromID string       `json:"from_id"`
	ToID   string       `json:"to_id"`
	Kind   RelationKind `json:"kind"`
}

// Locator addresses a span inside an artifact. A locator that names a
// representation addresses its text by rune offsets; one that names only the
// artifact addresses a page or a structured field; WholeDocument is the
// explicit, never implicit, way to cite an entire object.
type Locator struct {
	ArtifactID       string `json:"artifact_id"`
	RepresentationID string `json:"representation_id,omitempty"`
	Page             *int   `json:"page,omitempty"`
	CharStart        int    `json:"char_start,omitempty"`
	CharEnd          int    `json:"char_end,omitempty"`
	WholeDocument    bool   `json:"whole_document,omitempty"`
	// Field addresses one field of a structured record (a JSON pointer).
	Field string `json:"field,omitempty"`
}

// Validate reports whether the locator addresses something. A locator must name
// an artifact and exactly one way of pointing into it.
func (l Locator) Validate() error {
	if l.ArtifactID == "" {
		return errors.New("artifact: locator has no artifact id")
	}
	span := l.CharEnd > l.CharStart
	switch {
	case l.WholeDocument:
		if span || l.Field != "" {
			return errors.New("artifact: whole-document locator also carries a span")
		}
	case l.Field != "":
		if span {
			return errors.New("artifact: field locator also carries a span")
		}
	case span:
		if l.CharStart < 0 {
			return errors.New("artifact: locator span starts before zero")
		}
	case l.Page != nil:
		// A bare page is a valid, coarse locator.
	default:
		return errors.New("artifact: locator addresses nothing")
	}
	return nil
}

// Handle is what a capability or an event hands the model in place of bytes:
// enough to name and cite the artifact, nothing that needs a blob read.
type Handle struct {
	ArtifactID string `json:"artifact_id"`
	Filename   string `json:"filename,omitempty"`
	MediaType  string `json:"media_type"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
}

// HandleOf projects an artifact to its handle.
func HandleOf(a Artifact) Handle {
	return Handle{ArtifactID: a.ID, Filename: a.Filename, MediaType: a.MediaType, SizeBytes: a.SizeBytes, SHA256: a.SHA256}
}

// Content is a body that can be streamed once per Open. It is never serialized:
// a Pending carrying one must be consumed inside the step that ingests it, and
// the runtime refuses any result in which one survives.
type Content interface {
	Open() (io.ReadCloser, error)
	// Size is the byte length when known, or -1.
	Size() int64
}

// FromBytes wraps an in-memory body. Use it for small bodies; anything that may
// approach the store's ceiling should be spooled with FromFile.
func FromBytes(b []byte) Content { return bytesContent(b) }

type bytesContent []byte

func (b bytesContent) Open() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (b bytesContent) Size() int64 { return int64(len(b)) }

// FromFile wraps a file on disk, typically a temp file a provider spooled a
// large download into. The file is opened on each Open and never deleted here;
// the producer owns its lifetime.
func FromFile(path string) Content { return fileContent(path) }

type fileContent string

func (f fileContent) Open() (io.ReadCloser, error) { return os.Open(string(f)) }

func (f fileContent) Size() int64 {
	fi, err := os.Stat(string(f))
	if err != nil {
		return -1
	}
	return fi.Size()
}

// Pending is an artifact a provider or source produced and the runtime has not
// yet stored. Content carries the bytes; Text, when set, is a text body the
// producer already has (an email body, a page's extracted text) that the store
// keeps as the extracted_text representation without running a processor.
type Pending struct {
	Kind      Kind
	MediaType string
	Filename  string
	Source    Source
	Content   Content
	Text      string
	// Relations may reference artifacts that already exist by id, or the
	// pending artifacts of the same result by the placeholder "#<index>".
	Relations []Relation
}

// Validate checks the producer filled what the store cannot infer.
func (p Pending) Validate() error {
	switch {
	case !p.Kind.Valid():
		return errors.New("artifact: pending has no valid kind")
	case p.MediaType == "":
		return errors.New("artifact: pending has no media type")
	case p.Content == nil && p.Text == "":
		return errors.New("artifact: pending has neither content nor text")
	case p.Source.SourceInstanceID == "":
		return errors.New("artifact: pending has no source instance")
	case p.Source.RetrievedAt.IsZero():
		return errors.New("artifact: pending has no retrieval time")
	case !p.Source.Security.Classification.Valid():
		return errors.New("artifact: pending has no valid classification")
	}
	return nil
}
