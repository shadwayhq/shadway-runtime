package research

import "github.com/shadwayhq/shadway-runtime"

// f64 returns a pointer to a float64 literal, for the numeric ParamSpec bounds.
func f64(v float64) *float64 { return &v }

// Resource ceilings are part of the capability contract, not backend tuning:
// model-authored input and durable output must remain bounded before either
// can amplify into network, cost, or artifact storage.
const (
	// maxSearchResults bounds one research.search: a model needs a shortlist to
	// choose from, not a whole result page, and each hit costs a metered row.
	maxSearchResults = 10
	// maxReadURLs bounds one research.read. Reading is the expensive, artifact-
	// producing action; a handful of pages per call keeps a single proposal's
	// blast radius on cost and storage small.
	maxReadURLs = 5
	// maxSnippetChars bounds each search hit's text preview. The full page is
	// one research.read away; the snippet only has to let the model choose.
	maxSnippetChars = 600
	// maxReadChars bounds the text pulled per page into an artifact, so one
	// read cannot spool an unbounded document into the store.
	maxReadChars = 100_000
)

// Action names — the capability vocabulary this provider executes.
const (
	// ActionSearch finds public-web pages matching a query, as a shortlist of
	// candidate references.
	ActionSearch = "research.search"
	// ActionDeepSearch performs a more thorough, separately metered search.
	ActionDeepSearch = "research.deep_search"
	// ActionRead fetches the text of specific URLs as artifacts.
	ActionRead = "research.read"
	// ActionFind finds pages resembling a URL the caller already has.
	ActionFind = "research.find"
)

// Channel-level failure codes — the closed Result.Err set this provider emits,
// joining the SDK's shape-rejection codes (unknown_action, invalid_params) and
// no_grant. Stable and classifiable; never a raw vendor error string.
const (
	// ErrCodeSearchFailed: a search failed. A retry can incur provider costs;
	// the runtime must replay durable receipts or reconcile uncertain outcomes.
	ErrCodeSearchFailed = "search_failed"
	// ErrCodeReadFailed: a read failed for every requested URL, or the backend
	// call itself failed. Paid transport retries require durable reconciliation.
	ErrCodeReadFailed = "read_failed"
	// ErrCodeFindFailed: a find-similar failed. Paid retries need reconciliation.
	ErrCodeFindFailed = "find_failed"
)

// Actions is the declared vocabulary the proxy validates every proposal
// against (bound via the provider's Descriptor). Every action is a read: the
// research provider never mutates the outside world.
var Actions = shadway.MustVocabulary(
	shadway.ActionSpec{
		Name:        ActionSearch,
		Description: "Search the public web and return a bounded shortlist of candidate pages, newest and most relevant first. Read specific results to go deeper.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "query", Type: shadway.ParamString, Role: shadway.RoleNone, Required: true, MaxLen: 512,
				Description: "What to search for, in plain language."},
			{Key: "num_results", Type: shadway.ParamInteger, Role: shadway.RoleNone, Min: f64(1), Max: f64(maxSearchResults),
				Description: "Maximum candidates to return (default 5)."},
			{Key: "category", Type: shadway.ParamString, Role: shadway.RoleNone, MaxLen: 64,
				Description: "Optional Exa result category to focus the search (for example \"company\", \"research paper\", \"news\", \"pdf\")."},
			{Key: "start_published_date", Type: shadway.ParamString, Role: shadway.RoleNone,
				Description: "Only pages published at or after this RFC 3339 date."},
			{Key: "end_published_date", Type: shadway.ParamString, Role: shadway.RoleNone,
				Description: "Only pages published before this RFC 3339 date."},
		},
		Output: []shadway.ParamSpec{
			{Key: "results", Type: shadway.ParamObjectList, Required: true, MaxLen: maxSearchResults,
				Description: "Array of {url, title, author, published_date, snippet} candidate objects. A candidate is a reference, not stored content; read it to obtain an artifact."},
			{Key: "truncated", Type: shadway.ParamBoolean, Required: true,
				Description: "Whether the backend had more hits than were returned."},
		},
		Idempotent: true,
	},
	shadway.ActionSpec{
		Name:        ActionDeepSearch,
		Description: "Search the public web more thoroughly and return up to ten candidate pages. Read chosen results to obtain artifacts.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "query", Type: shadway.ParamString, Role: shadway.RoleNone, Required: true, MaxLen: 512,
				Description: "What to search for, in plain language."},
			{Key: "num_results", Type: shadway.ParamInteger, Role: shadway.RoleNone, Min: f64(1), Max: f64(maxSearchResults),
				Description: "Maximum candidates to return (default 5)."},
		},
		Output: []shadway.ParamSpec{
			{Key: "results", Type: shadway.ParamObjectList, Required: true, MaxLen: maxSearchResults,
				Description: "Array of {url, title, author, published_date, snippet} candidate objects."},
			{Key: "truncated", Type: shadway.ParamBoolean, Required: true,
				Description: "Whether the backend had more hits than were returned."},
		},
		Idempotent: true,
	},
	shadway.ActionSpec{
		Name:        ActionRead,
		Description: "Fetch the text of specific web pages as artifacts. Give the URLs from a search or find result. Each retrieved page becomes an artifact; per-URL statuses report any that could not be read.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "urls", Type: shadway.ParamStringList, Role: shadway.RoleRecord, Required: true, MaxLen: maxReadURLs,
				Description: "The page URLs to read, from a prior search or find result."},
		},
		// The stored pages' handles arrive under the platform's standard
		// "artifacts" output, added by the runtime after the read; the channel
		// itself emits only the per-URL statuses.
		Output: []shadway.ParamSpec{
			{Key: "statuses", Type: shadway.ParamObjectList, Required: true, MaxLen: maxReadURLs,
				Description: "Array of {url, ok, error} objects, one per requested URL, in request order. ok true means the page was read and an artifact produced."},
		},
		Idempotent: true,
	},
	shadway.ActionSpec{
		Name:        ActionFind,
		Description: "Find public-web pages resembling a URL you already have, as a bounded shortlist of candidate references.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "url", Type: shadway.ParamString, Role: shadway.RoleRecipient, Required: true, MaxLen: 2048,
				Description: "The URL to find similar pages to."},
			{Key: "num_results", Type: shadway.ParamInteger, Role: shadway.RoleNone, Min: f64(1), Max: f64(maxSearchResults),
				Description: "Maximum candidates to return (default 5)."},
		},
		Output: []shadway.ParamSpec{
			{Key: "results", Type: shadway.ParamObjectList, Required: true, MaxLen: maxSearchResults,
				Description: "Array of {url, title, author, published_date, snippet} candidate objects."},
			{Key: "truncated", Type: shadway.ParamBoolean, Required: true,
				Description: "Whether the backend had more hits than were returned."},
		},
		Idempotent: true,
	},
)
