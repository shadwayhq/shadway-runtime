// Package source defines the evidence-sourcing vocabulary: the bodies of
// information a mandate is allowed to search and fetch from, the references
// and candidates they yield, and the adapter interfaces every source
// implements.
//
// It is a leaf: it imports only artifact and epistemic. The retrieval gateway,
// the router, and the retriever live above it.
//
// The shape is deliberately not "the web" or "a mailbox". A SourceInstance is
// any queryable body of information a connection exposes: one Google Workspace
// connection exposes a Gmail source and a Drive source; a policy corpus, a
// ticketing system, and the public web are sources too. Adding a source is an
// adapter that implements EvidenceSource and, when it can, the optional
// Searcher, Querier, or LookupSource interfaces.
//
// A Candidate is a reference plus a snippet and is never stored as an artifact.
// An Artifact is created only by Fetch.
package source

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
)

// Kind names the adapter family a source instance is backed by.
type Kind string

// Source kinds.
const (
	KindPublicWeb        Kind = "public_web"
	KindGmail            Kind = "gmail"
	KindGoogleDrive      Kind = "google_drive"
	KindSlack            Kind = "slack"
	KindGitHub           Kind = "github"
	KindSharePoint       Kind = "sharepoint"
	KindStructuredSystem Kind = "structured_system"
	KindPolicyCorpus     Kind = "policy_corpus"
	KindHuman            Kind = "human"
)

// InformationDomain is the subject area a source covers, in the vocabulary
// the router and the research planner share.
type InformationDomain string

// Information domains. A source declares the domains it covers; a need
// declares the domains it concerns; the router intersects them.
const (
	DomainCorrespondence InformationDomain = "correspondence"
	DomainAgreements     InformationDomain = "agreements"
	DomainPolicy         InformationDomain = "policy"
	DomainRegulation     InformationDomain = "regulation"
	DomainAccounts       InformationDomain = "accounts"
	DomainInternal       InformationDomain = "internal"
	DomainPublic         InformationDomain = "public"
	DomainEngineering    InformationDomain = "engineering"
)

// ObjectKind is what kind of object a source yields, in the artifact
// vocabulary.
type ObjectKind = artifact.Kind

// Modes says which optional interfaces an adapter implements. The runtime
// reads it to route; it never calls an interface the adapter did not declare.
type Modes struct {
	Search bool `json:"search"`
	Query  bool `json:"query"`
	Lookup bool `json:"lookup"`
}

// FreshnessProfile is how current a source's objects are.
type FreshnessProfile string

// Freshness profiles.
const (
	// FreshnessLive: every fetch reads the current state of the object.
	FreshnessLive FreshnessProfile = "live"
	// FreshnessIndexed: results come from an index that lags the source.
	FreshnessIndexed FreshnessProfile = "indexed"
	// FreshnessStatic: objects do not change after they are written.
	FreshnessStatic FreshnessProfile = "static"
)

// Descriptor is what an adapter declares about the source it exposes. It is a
// routing input and an authenticity bound, never an evidence conclusion: the
// object that comes back is classified on its own content.
type Descriptor struct {
	Kind        Kind                `json:"kind"`
	Domains     []InformationDomain `json:"domains"`
	ObjectKinds []ObjectKind        `json:"object_kinds"`
	Modes       Modes               `json:"modes"`
	Freshness   FreshnessProfile    `json:"freshness"`
	// PossibleSourceClasses is the set of classes an object from this source
	// can be classified as. The router uses it to exclude a source when a
	// need requires a class the source cannot yield (the public web cannot
	// yield the principal's signed agreement; a drive can).
	PossibleSourceClasses []epistemic.SourceClass `json:"possible_source_classes"`
	// AuthenticityFloor is the weakest authenticity the source vouches for.
	AuthenticityFloor epistemic.Authenticity `json:"authenticity_floor"`
}

// Validate reports whether the descriptor is complete.
func (d Descriptor) Validate() error {
	switch {
	case d.Kind == "":
		return errors.New("source: descriptor has no kind")
	case len(d.Domains) == 0:
		return errors.New("source: descriptor covers no domains")
	case len(d.ObjectKinds) == 0:
		return errors.New("source: descriptor yields no object kinds")
	case !d.AuthenticityFloor.Valid():
		return errors.New("source: descriptor has no valid authenticity floor")
	case d.Freshness == "":
		return errors.New("source: descriptor has no freshness profile")
	}
	for _, c := range d.PossibleSourceClasses {
		if !c.Valid() {
			return errors.New("source: descriptor lists unknown source class " + string(c))
		}
	}
	for _, k := range d.ObjectKinds {
		if !k.Valid() {
			return errors.New("source: descriptor lists unknown object kind " + string(k))
		}
	}
	return nil
}

// Ref identifies one object in one source instance. ExternalID is the
// source's own identifier; Version is the source's version of the object when
// it has one. A Ref is a name, never an authorization: Fetch re-checks the
// mandate and the source's native permissions every time.
type Ref struct {
	SourceInstanceID string `json:"source_instance_id"`
	ExternalID       string `json:"external_id"`
	Version          string `json:"version,omitempty"`
}

// Candidate is a search hit: a reference with enough context for a planner to
// decide whether to fetch it. It carries no body and is never stored as an
// artifact. Snippet and Title are source content and are treated as
// untrusted text.
type Candidate struct {
	Ref        Ref                     `json:"ref"`
	Title      string                  `json:"title,omitempty"`
	Snippet    string                  `json:"snippet,omitempty"`
	Kind       ObjectKind              `json:"kind"`
	CreatedAt  *time.Time              `json:"created_at,omitempty"`
	ModifiedAt *time.Time              `json:"modified_at,omitempty"`
	URI        string                  `json:"uri,omitempty"`
	Security   artifact.SourceSecurity `json:"security"`
}

// Bounds on what a source may return per call and how large a snippet may be.
// The runtime truncates past them; an adapter that respects them avoids the
// truncation.
const (
	MaxCandidates      = 50
	MaxSnippetRunes    = 600
	MaxQueryRunes      = 1000
	MaxCandidateTitles = 300
)

// Scope narrows a source instance to part of its contents: labels, folders,
// channels, repositories, date windows. Keys are adapter-defined. Include
// restricts to the listed values; Exclude removes them. An empty scope is the
// whole instance.
type Scope struct {
	Include map[string][]string `json:"include,omitempty"`
	Exclude map[string][]string `json:"exclude,omitempty"`
}

// IsEmpty reports whether the scope narrows nothing.
func (s Scope) IsEmpty() bool { return len(s.Include) == 0 && len(s.Exclude) == 0 }

// Within reports whether s requests no more than outer permits. For every
// key outer includes, s must include only a subset of those values (or the
// same key with values inside them); every value outer excludes, s must
// exclude too. An empty outer permits everything.
func (s Scope) Within(outer Scope) bool {
	for key, allowed := range outer.Include {
		requested, ok := s.Include[key]
		if !ok {
			// The inner scope asks for everything under this key; the outer
			// scope permits only a subset.
			return false
		}
		for _, v := range requested {
			if !slices.Contains(allowed, v) {
				return false
			}
		}
	}
	for key, denied := range outer.Exclude {
		for _, v := range denied {
			if !slices.Contains(s.Exclude[key], v) {
				return false
			}
		}
	}
	return true
}

// Intersect returns the scope both s and other permit: the union of
// exclusions and, for every key either includes, the values both allow.
func (s Scope) Intersect(other Scope) Scope {
	out := Scope{}
	keys := map[string]bool{}
	for k := range s.Include {
		keys[k] = true
	}
	for k := range other.Include {
		keys[k] = true
	}
	for k := range keys {
		a, aok := s.Include[k]
		b, bok := other.Include[k]
		var vals []string
		switch {
		case aok && bok:
			for _, v := range a {
				if slices.Contains(b, v) {
					vals = append(vals, v)
				}
			}
		case aok:
			vals = append(vals, a...)
		default:
			vals = append(vals, b...)
		}
		if out.Include == nil {
			out.Include = map[string][]string{}
		}
		sort.Strings(vals)
		out.Include[k] = vals
	}
	for _, src := range []Scope{s, other} {
		for k, vals := range src.Exclude {
			if out.Exclude == nil {
				out.Exclude = map[string][]string{}
			}
			for _, v := range vals {
				if !slices.Contains(out.Exclude[k], v) {
					out.Exclude[k] = append(out.Exclude[k], v)
				}
			}
			sort.Strings(out.Exclude[k])
		}
	}
	return out
}

// SearchRequest asks a Searcher for candidates. Scope is the effective
// scope the runtime computed (mandate ∩ instance ∩ request); an adapter
// enforces it in its query and never widens it.
type SearchRequest struct {
	Query   string              `json:"query"`
	Domains []InformationDomain `json:"domains,omitempty"`
	Scope   Scope               `json:"scope"`
	Limit   int                 `json:"limit"`
	After   *time.Time          `json:"after,omitempty"`
	Before  *time.Time          `json:"before,omitempty"`
	// Filters are adapter-defined and validated by the adapter. Unknown
	// filters are an error, never ignored.
	Filters map[string]string `json:"filters,omitempty"`
}

// SearchResult is what a Searcher returns.
type SearchResult struct {
	Candidates []Candidate `json:"candidates"`
	// Truncated is true when the source had more hits than Limit.
	Truncated   bool   `json:"truncated"`
	CostNanoUSD int64  `json:"cost_nano_usd"`
	RequestID   string `json:"request_id,omitempty"`
}

// FetchOptions bounds a fetch.
type FetchOptions struct {
	// MaxBytes is the largest body the caller will accept.
	MaxBytes int64
	// WantText asks the adapter to include extracted text when it has it
	// cheaply (a web reader's page text, an email body).
	WantText bool
}

// Fetched is what Fetch returns. Exactly one of ExistingArtifactID and
// Pending is set: a source whose objects are already artifacts (uploads, a
// cached index) names the artifact; every other source returns the object
// for the runtime to store.
type Fetched struct {
	Ref                Ref
	ExistingArtifactID string
	Pending            *artifact.Pending
	CostNanoUSD        int64
}

// Validate reports whether exactly one result form is set. It does not
// validate the pending artifact itself: the retriever stamps the instance
// id and the retrieval time before it validates the object.
func (f Fetched) Validate() error {
	switch {
	case f.ExistingArtifactID == "" && f.Pending == nil:
		return errors.New("source: fetched carries neither an artifact id nor a pending artifact")
	case f.ExistingArtifactID != "" && f.Pending != nil:
		return errors.New("source: fetched carries both an artifact id and a pending artifact")
	}
	return nil
}

// QueryRequest is a structured query against a system of record. Query is in
// the adapter's own language; Scope is enforced by the adapter.
type QueryRequest struct {
	Query string            `json:"query"`
	Scope Scope             `json:"scope"`
	Limit int               `json:"limit"`
	Args  map[string]string `json:"args,omitempty"`
}

// QueryResult is a structured query's rows, as candidates for structured
// records the planner can fetch.
type QueryResult struct {
	Candidates  []Candidate `json:"candidates"`
	Truncated   bool        `json:"truncated"`
	CostNanoUSD int64       `json:"cost_nano_usd"`
}

// LookupRequest fetches an object by a key the caller already holds (a URL,
// an invoice number) rather than by a Ref a search produced.
type LookupRequest struct {
	Key     string
	Scope   Scope
	Options FetchOptions
}

// EvidenceSource is the one interface every source adapter implements.
// Fetch runs as the delegated principal: the source's own authorization is
// the first gate, and the adapter never reads more than that principal may.
// A Pending result must carry ref.SourceInstanceID in Source.SourceInstanceID
// and the object's own id in Source.ExternalID.
type EvidenceSource interface {
	Descriptor() Descriptor
	Fetch(ctx context.Context, ref Ref, opts FetchOptions) (Fetched, error)
}

// Searcher is implemented by sources that support text or semantic search.
type Searcher interface {
	Search(ctx context.Context, req SearchRequest) (SearchResult, error)
}

// Querier is implemented by structured systems that answer queries in their
// own language.
type Querier interface {
	Query(ctx context.Context, req QueryRequest) (QueryResult, error)
}

// LookupSource is implemented by sources that resolve a caller-held key.
type LookupSource interface {
	Lookup(ctx context.Context, req LookupRequest) (Fetched, error)
}

// Errors an adapter returns. Callers match them across adapters.
var (
	// ErrNotFound: the ref names no object the delegated principal may read.
	// Adapters return it for "does not exist" and for "not permitted" alike,
	// so possession of a Ref reveals nothing about objects outside the
	// principal's visibility.
	ErrNotFound = errors.New("source: object not found")
	// ErrUnsupportedFilter: the request carried a filter the adapter does not
	// define.
	ErrUnsupportedFilter = errors.New("source: unsupported filter")
	// ErrScope: the adapter cannot express the requested scope.
	ErrScope = errors.New("source: scope not expressible for this source")
	// ErrTooLarge: the object exceeds FetchOptions.MaxBytes.
	ErrTooLarge = errors.New("source: object exceeds size bound")
)

// Status is a source instance's availability.
type Status string

// Instance statuses.
const (
	StatusActive         Status = "active"
	StatusRequiresAction Status = "requires_action"
	StatusDisabled       Status = "disabled"
)

// Instance is a queryable body of information exposed by a connection, as
// the control plane records it. Scope is the instance ceiling: no mandate
// grant reaches outside it.
type Instance struct {
	ID           string     `json:"id"`
	OrgID        string     `json:"org_id"`
	Kind         Kind       `json:"kind"`
	ConnectionID string     `json:"connection_id,omitempty"`
	Status       Status     `json:"status"`
	Scope        Scope      `json:"scope"`
	Descriptor   Descriptor `json:"descriptor"`
	// DisplayName is for operators and the planner's catalog listing.
	DisplayName    string    `json:"display_name,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	LastVerifiedAt time.Time `json:"last_verified_at,omitzero"`
}

// PublicWebInstanceID is the durable id of an organization's public web
// source in one mode. Signed mandates reference it, so it must survive
// redeploys and re-provisioning of the vendor binding behind it. Test mode
// gets its own instance because artifacts, mandates, and connections are
// all mode-scoped.
func PublicWebInstanceID(orgID, mode string) string {
	return builtinInstanceID("src_public_web_", orgID, mode)
}

// HumanInstanceID is the durable id of an organization's upload source in
// one mode.
func HumanInstanceID(orgID, mode string) string {
	return builtinInstanceID("src_human_", orgID, mode)
}

func builtinInstanceID(prefix, orgID, mode string) string {
	if mode == "live" || mode == "" {
		return prefix + orgID
	}
	return prefix + orgID + "_" + mode
}
