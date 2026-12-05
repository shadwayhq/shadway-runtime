package connectors

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Status is where a connector stands in the catalog.
type Status string

// Catalog statuses. A coming_soon manifest is identity and plans only; it has
// no adapter and cannot be connected.
const (
	StatusAvailable  Status = "available"
	StatusBeta       Status = "beta"
	StatusComingSoon Status = "coming_soon"
)

// AuthKind is how a person authorizes a connection.
type AuthKind string

// Auth kinds. Broker means the auth broker holds the vendor credential and
// requests are relayed through it.
const (
	AuthOAuth2   AuthKind = "oauth2"
	AuthAPIToken AuthKind = "api_token"
	AuthBasic    AuthKind = "basic"
	AuthBroker   AuthKind = "broker"
)

// FieldType is a field's value type.
type FieldType string

// Field types.
const (
	TypeString   FieldType = "string"
	TypeNumber   FieldType = "number"
	TypeInteger  FieldType = "integer"
	TypeBoolean  FieldType = "boolean"
	TypeDate     FieldType = "date"
	TypeDateTime FieldType = "datetime"
	TypeEmail    FieldType = "email"
	TypeURL      FieldType = "url"
	TypeFile     FieldType = "file"
	TypeObject   FieldType = "object"
	TypeList     FieldType = "list"
)

// Input roles the classifier reads. They are plain strings until the
// classifier's role type lands; the values are the same.
const (
	RoleRecipient = "recipient"
	RoleAmount    = "amount"
	RoleCurrency  = "currency"
	RoleRecord    = "record"
	RoleFreeText  = "free_text"
	RoleSensitive = "sensitive"
	RoleNone      = "none"
)

// Roles is the closed set of input roles.
var Roles = []string{RoleRecipient, RoleAmount, RoleCurrency, RoleRecord, RoleFreeText, RoleSensitive, RoleNone}

// IdempotencyStrategy is how an object's writes survive a replay.
type IdempotencyStrategy string

// Idempotency strategies.
//
//   - external_id: the vendor dedupes on an id or key we supply.
//   - lookup_before_create: a stable marker derived from the idempotency key
//     is written with the record, and a replay finds it before creating.
//   - store_claimed: an at-most-once claim in our store; an interrupted
//     attempt with no way to probe is reported as unknown_outcome.
//   - natural: the write sets a target state, so repeating it is harmless.
const (
	IdempotencyExternalID         IdempotencyStrategy = "external_id"
	IdempotencyLookupBeforeCreate IdempotencyStrategy = "lookup_before_create"
	IdempotencyStoreClaimed       IdempotencyStrategy = "store_claimed"
	IdempotencyNatural            IdempotencyStrategy = "natural"
)

// EffectType is what an operation does to the outside world, in the terms
// workspace rules, a job's authority and an action's contract are written
// in. It is declared once per operation by the connector, never by a model,
// so an action's changes are derived from its steps.
type EffectType string

// Effect types. There is deliberately no generic "write": a rule about
// sending email or sharing a folder has to be expressible.
const (
	EffectRead         EffectType = "read"
	EffectCreate       EffectType = "create"
	EffectModify       EffectType = "modify"
	EffectDelete       EffectType = "delete"
	EffectSend         EffectType = "send"
	EffectCommitMoney  EffectType = "commit_money"
	EffectChangeAccess EffectType = "change_access"
	// EffectAgree signs or agrees to terms on the workspace's behalf, such as
	// an e-signature. Rules about agreeing match it; agreeing inside an
	// ordinary message is a send.
	EffectAgree EffectType = "agree"
)

// EffectTypes is the closed set, in documentation order.
var EffectTypes = []EffectType{EffectRead, EffectCreate, EffectModify, EffectDelete, EffectSend, EffectCommitMoney, EffectChangeAccess, EffectAgree}

// Valid reports whether e is in the closed set.
func (e EffectType) Valid() bool { return slices.Contains(EffectTypes, e) }

// TriggerKind is how a trigger learns about changes.
type TriggerKind string

// Trigger kinds. Every webhook trigger has a backstop poll.
const (
	TriggerWebhook TriggerKind = "webhook"
	TriggerPoll    TriggerKind = "poll"
)

// MetadataKind is where a connector's objects and fields come from.
type MetadataKind string

// Metadata sources.
const (
	MetadataStatic   MetadataKind = "static"
	MetadataEndpoint MetadataKind = "endpoint"
	MetadataOpenAPI  MetadataKind = "openapi"
)

// Manifest is a connector's declaration. See the package documentation.
type Manifest struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Domain      string `json:"domain"`
	Description string `json:"description"`
	Status      Status `json:"status"`
	// Family groups connectors that share one sign-in ("microsoft", "google").
	Family     string         `json:"family,omitempty"`
	Auth       Auth           `json:"auth"`
	Scopes     []ScopeLevel   `json:"scopes,omitempty"`
	Metadata   MetadataSource `json:"metadata"`
	Objects    []Object       `json:"objects,omitempty"`
	Operations []Operation    `json:"operations,omitempty"`
	Triggers   []Trigger      `json:"triggers,omitempty"`
	Limits     Limits         `json:"limits"`
	Errors     []ErrorRule    `json:"errors,omitempty"`
	Templates  []Template     `json:"templates,omitempty"`
	// Tools names the operations a job may use directly, the way the app
	// names them ("gmail.send" rather than create a message).
	Tools []Tool `json:"tools,omitempty"`
	// Notes is design guidance for whoever builds or reviews the connector:
	// relationships to other capabilities, vendor quirks, open decisions.
	Notes string `json:"notes,omitempty"`
}

// Auth declares how a connection is authorized.
type Auth struct {
	Kind   AuthKind    `json:"kind"`
	OAuth2 *OAuth2     `json:"oauth2,omitempty"`
	Fields []AuthField `json:"fields,omitempty"`
	// Broker names the auth broker's toolkit for this app. When the
	// deployment has no OAuth client for the vendor, connecting goes through
	// the broker instead.
	Broker *Broker `json:"broker,omitempty"`
}

// OAuth2 declares an authorization-code flow.
type OAuth2 struct {
	// Provider selects the deployment's OAuth client ("google", "microsoft").
	Provider string `json:"provider"`
	// AuthorizeURL and TokenURL may contain {tenant}, filled from the
	// deployment's tenant setting.
	AuthorizeURL string `json:"authorize_url"`
	TokenURL     string `json:"token_url"`
	// AdminConsentURL, when set, is where an administrator grants the app
	// for a whole organization. It may contain {tenant}.
	AdminConsentURL string       `json:"admin_consent_url,omitempty"`
	Scopes          []OAuthScope `json:"scopes"`
	// AdminConsent reports that many organizations need an administrator to
	// approve these scopes before members can connect.
	AdminConsent bool              `json:"admin_consent"`
	PKCE         bool              `json:"pkce"`
	AuthParams   map[string]string `json:"auth_params,omitempty"`
	// Verification is a note on what the vendor requires before these scopes
	// can be offered to the public (app verification, security review).
	Verification string `json:"verification,omitempty"`
}

// OAuthScope is one requested scope and what it is for, in plain language.
type OAuthScope struct {
	Name    string `json:"name"`
	Purpose string `json:"purpose"`
	// Sensitivity is the vendor's classification: "", "sensitive" or
	// "restricted".
	Sensitivity string `json:"sensitivity,omitempty"`
}

// ScopeNames returns the scope strings in order.
func (o OAuth2) ScopeNames() []string {
	names := make([]string, 0, len(o.Scopes))
	for _, s := range o.Scopes {
		names = append(names, s.Name)
	}
	return names
}

// AuthField is one guided-form field for token or basic auth.
type AuthField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Help     string `json:"help,omitempty"`
	Secret   bool   `json:"secret"`
	Required bool   `json:"required"`
}

// Broker names the auth broker toolkit.
type Broker struct {
	Toolkit string `json:"toolkit"`
}

// ScopeLevel is one account-scoping picker, such as company → project.
type ScopeLevel struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	// Parent is the level that must be selected first.
	Parent string `json:"parent,omitempty"`
	// Optional levels may be left unselected (a personal drive needs no site).
	Optional bool `json:"optional,omitempty"`
}

// MetadataSource says how objects and fields are discovered.
type MetadataSource struct {
	Kind         MetadataKind `json:"kind"`
	Description  string       `json:"description"`
	CustomFields bool         `json:"custom_fields"`
}

// Object is a type of record offered as Look up / Create / Update / Delete.
type Object struct {
	Name        string      `json:"name"`
	Label       string      `json:"label"`
	Description string      `json:"description,omitempty"`
	Operations  []string    `json:"operations"`
	Fields      []Field     `json:"fields,omitempty"`
	Idempotency Idempotency `json:"idempotency"`
	// Verify maps each write operation to how its result is read back.
	Verify map[string]VerifyTemplate `json:"verify,omitempty"`
	// Effects maps each write operation to what it does. Lookups are reads
	// and need no entry.
	Effects map[string]EffectType `json:"effects,omitempty"`
	// Dynamic reports that the object's fields come from Metadata (a sheet's
	// columns) rather than from Fields alone.
	Dynamic bool `json:"dynamic,omitempty"`
}

// Supports reports whether the object offers op.
func (o Object) Supports(op string) bool { return slices.Contains(o.Operations, op) }

// Field is one input or output field.
type Field struct {
	Key         string    `json:"key"`
	Label       string    `json:"label"`
	Type        FieldType `json:"type"`
	Role        string    `json:"role"`
	Required    bool      `json:"required,omitempty"`
	ReadOnly    bool      `json:"read_only,omitempty"`
	Description string    `json:"description,omitempty"`
	// Operations limits the field to some operations; empty means all.
	Operations []string `json:"operations,omitempty"`
	// Location marks a field that says where a record lives or which record
	// an operation targets (a folder, a sheet, a calendar, a record id),
	// rather than what the record says. An action that fixes a location may
	// change it without changing what it promises; one that fixes content
	// may not.
	Location bool `json:"location,omitempty"`
	// EventStart marks the field holding when an event starts, EventZone the
	// zone a start without an offset is in, and Calendar the field naming the
	// calendar it is on. Workspace rules read them, as in "ask before booking
	// anything after a job's due date".
	EventStart bool `json:"event_start,omitempty"`
	EventZone  bool `json:"event_zone,omitempty"`
	Calendar   bool `json:"calendar,omitempty"`
	// Files marks a list whose items are files: records with filename,
	// mime_type and content_base64, as an attachment or file look-up returns
	// them. Other lists also take a single value, as "to" takes one address.
	Files bool `json:"files,omitempty"`
	// ContentSwitch marks the look-up parameter that makes each record carry
	// its file content; without it the records name files but hold none.
	ContentSwitch bool `json:"content_switch,omitempty"`
}

// ContentSwitch marks f as the parameter that makes a look-up return file
// content.
func ContentSwitch(f Field) Field {
	f.ContentSwitch = true
	return f
}

// Describe sets what a field means, for the people and the model choosing
// values for it.
func Describe(f Field, description string) Field {
	f.Description = description
	return f
}

// FileList marks f as a list of files.
func FileList(f Field) Field {
	f.Files = true
	return f
}

// Location marks f as a location field.
func Location(f Field) Field {
	f.Location = true
	return f
}

// EventStart marks f as the field holding when an event starts.
func EventStart(f Field) Field {
	f.EventStart = true
	return f
}

// EventZone marks f as the field holding the zone of an event's start.
func EventZone(f Field) Field {
	f.EventZone = true
	return f
}

// CalendarField marks f as the location field naming an event's calendar.
func CalendarField(f Field) Field {
	f.Calendar, f.Location = true, true
	return f
}

// Idempotency declares an object's replay strategy.
type Idempotency struct {
	Strategy IdempotencyStrategy `json:"strategy"`
	// Marker names where a lookup_before_create marker or an external id is
	// written (an extended property, a column, app properties).
	Marker string `json:"marker,omitempty"`
	Notes  string `json:"notes,omitempty"`
}

// VerifyTemplate says how a write is read back by a Verify node.
type VerifyTemplate struct {
	// Operation is the read performed, normally lookup.
	Operation string `json:"operation"`
	// By names the output field of the write that identifies the record.
	By string `json:"by"`
	// Compare lists the written fields that must read back equal.
	Compare []string `json:"compare,omitempty"`
	Notes   string   `json:"notes,omitempty"`
}

// Operation is an extra verb offered as a Call-API template.
type Operation struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Method      string `json:"method,omitempty"`
	Path        string `json:"path,omitempty"`
	Idempotent  bool   `json:"idempotent"`
	// Effect is what the operation does; a POST that only reads is a read.
	Effect EffectType `json:"effect"`
	Fields []Field    `json:"fields,omitempty"`
}

// Tool is an app-native name for one operation, offered to jobs as a tool.
// Its inputs are the operation's fields and what it does is the operation's
// effect type; the name and description are all a tool adds.
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Object and Operation name the object operation; for an extra
	// operation, Operation is call and Call names it.
	Object    string `json:"object,omitempty"`
	Operation string `json:"operation"`
	Call      string `json:"call,omitempty"`
}

// Tool returns the named tool.
func (m Manifest) Tool(name string) (Tool, bool) {
	for _, t := range m.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// Trigger declares a change source.
type Trigger struct {
	Key         string       `json:"key"`
	Label       string       `json:"label"`
	Description string       `json:"description,omitempty"`
	Object      string       `json:"object,omitempty"`
	Kind        TriggerKind  `json:"kind"`
	Webhook     *WebhookSpec `json:"webhook,omitempty"`
	// Poll is the trigger's poll: the whole mechanism for a poll trigger and
	// the backstop for a webhook trigger.
	Poll PollSpec `json:"poll"`
}

// WebhookSpec says how a webhook subscription is made and checked.
type WebhookSpec struct {
	Subscribe    string `json:"subscribe"`
	Verification string `json:"verification"`
	// MaxLifetimeMinutes is the vendor's longest subscription lifetime;
	// RenewBeforeMinutes is how long before expiry it is renewed.
	MaxLifetimeMinutes int `json:"max_lifetime_minutes"`
	RenewBeforeMinutes int `json:"renew_before_minutes"`
}

// PollSpec describes a cursor poll.
type PollSpec struct {
	Cursor          string `json:"cursor"`
	PageSize        int    `json:"page_size"`
	IntervalSeconds int    `json:"interval_seconds"`
}

// Limits are the connector's pacing and pagination facts.
type Limits struct {
	RequestsPerSecond float64 `json:"requests_per_second"`
	Burst             int     `json:"burst"`
	Concurrency       int     `json:"concurrency"`
	Pagination        string  `json:"pagination"`
	// MaxUploadBytes bounds file content a write accepts, when relevant.
	MaxUploadBytes int64 `json:"max_upload_bytes,omitempty"`
}

// ErrorRule maps a vendor failure to the closed set. Match is "http:<status>"
// or "vendor:<code>".
type ErrorRule struct {
	Match string `json:"match"`
	Code  Code   `json:"code"`
	Notes string `json:"notes,omitempty"`
}

// TemplateKind is what a starter template builds.
type TemplateKind string

// Template kinds.
const (
	TemplateAction     TemplateKind = "action"
	TemplateAutomation TemplateKind = "automation"
)

// Template is a starter action or automation. Graph is an opaque graph
// document; the recipe runtime's graph package validates it.
type Template struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Kind        TemplateKind    `json:"kind"`
	Graph       json.RawMessage `json:"graph"`
}

// Object returns the named object.
func (m Manifest) Object(name string) (Object, bool) {
	for _, o := range m.Objects {
		if o.Name == name {
			return o, true
		}
	}
	return Object{}, false
}

// EffectOf returns what an object operation, or a named extra operation when
// op is call, does. ok is false for an operation the manifest does not offer.
func (m Manifest) EffectOf(object, op, operation string) (EffectType, bool) {
	if op == OpCall {
		for _, o := range m.Operations {
			if o.Name == operation {
				return o.Effect, true
			}
		}
		return "", false
	}
	o, ok := m.Object(object)
	if !ok || !o.Supports(op) {
		return "", false
	}
	if op == OpLookup {
		return EffectRead, true
	}
	e, ok := o.Effects[op]
	return e, ok
}

// FieldsOf returns the fields an object operation, or a named extra
// operation when op is call, takes.
func (m Manifest) FieldsOf(object, op, operation string) []Field {
	if op == OpCall {
		for _, o := range m.Operations {
			if o.Name == operation {
				return slices.Clone(o.Fields)
			}
		}
		return nil
	}
	o, ok := m.Object(object)
	if !ok {
		return nil
	}
	var out []Field
	for _, f := range o.Fields {
		if len(f.Operations) == 0 || slices.Contains(f.Operations, op) {
			out = append(out, f)
		}
	}
	return out
}

// Trigger returns the named trigger.
func (m Manifest) Trigger(key string) (Trigger, bool) {
	for _, t := range m.Triggers {
		if t.Key == key {
			return t, true
		}
	}
	return Trigger{}, false
}

var (
	idPattern     = regexp.MustCompile(`^[a-z][a-z0-9_]{1,62}$`)
	domainPattern = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)
	toolPattern   = regexp.MustCompile(`^[a-z][a-z0-9]*\.[a-z][a-z0-9_]*$`)
)

// Validate checks the manifest's shape. A coming_soon manifest needs identity,
// a description and planned objects; everything else must be fully declared.
func (m Manifest) Validate() error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("connector %s: "+format, append([]any{m.ID}, args...)...))
	}
	if !idPattern.MatchString(m.ID) {
		fail("id must be snake_case")
	}
	if strings.TrimSpace(m.Name) == "" {
		fail("name is required")
	}
	if !domainPattern.MatchString(m.Domain) {
		fail("domain %q is not a bare domain", m.Domain)
	}
	if strings.TrimSpace(m.Description) == "" {
		fail("description is required")
	}
	switch m.Status {
	case StatusAvailable, StatusBeta:
	case StatusComingSoon:
		if len(m.Objects) == 0 {
			fail("coming_soon manifest must list its planned objects")
		}
		for _, o := range m.Objects {
			if !idPattern.MatchString(o.Name) || o.Label == "" {
				fail("planned object %q needs a snake_case name and a label", o.Name)
			}
		}
		return errors.Join(errs...)
	default:
		fail("status %q is not available, beta or coming_soon", m.Status)
	}
	errs = append(errs, m.validateAuth()...)
	objects := make(map[string]bool, len(m.Objects))
	if len(m.Objects) == 0 {
		fail("at least one object is required")
	}
	for _, o := range m.Objects {
		objects[o.Name] = true
		errs = append(errs, m.validateObject(o)...)
	}
	levels := make(map[string]bool, len(m.Scopes))
	for _, s := range m.Scopes {
		if !idPattern.MatchString(s.Key) || s.Label == "" {
			fail("scope level %q needs a snake_case key and a label", s.Key)
		}
		if s.Parent != "" && !levels[s.Parent] {
			fail("scope level %q names parent %q before it is declared", s.Key, s.Parent)
		}
		levels[s.Key] = true
	}
	switch m.Metadata.Kind {
	case MetadataStatic, MetadataEndpoint, MetadataOpenAPI:
	default:
		fail("metadata kind %q is not static, endpoint or openapi", m.Metadata.Kind)
	}
	for _, op := range m.Operations {
		if !idPattern.MatchString(op.Name) || op.Label == "" {
			fail("operation %q needs a snake_case name and a label", op.Name)
		}
		if !op.Effect.Valid() {
			fail("operation %q needs an effect type", op.Name)
		}
		errs = append(errs, validateFields(m.ID, "operation "+op.Name, op.Fields)...)
	}
	for _, t := range m.Triggers {
		if !idPattern.MatchString(t.Key) || t.Label == "" {
			fail("trigger %q needs a snake_case key and a label", t.Key)
		}
		if t.Object != "" && !objects[t.Object] {
			fail("trigger %q names unknown object %q", t.Key, t.Object)
		}
		if t.Poll.Cursor == "" || t.Poll.IntervalSeconds <= 0 {
			fail("trigger %q needs a poll cursor and interval (the backstop for a webhook)", t.Key)
		}
		switch t.Kind {
		case TriggerPoll:
		case TriggerWebhook:
			if t.Webhook == nil || t.Webhook.Subscribe == "" || t.Webhook.Verification == "" {
				fail("webhook trigger %q must say how it subscribes and verifies", t.Key)
			} else if t.Webhook.RenewBeforeMinutes <= 0 || t.Webhook.RenewBeforeMinutes >= t.Webhook.MaxLifetimeMinutes {
				fail("webhook trigger %q renews outside its lifetime", t.Key)
			}
		default:
			fail("trigger %q kind %q is not webhook or poll", t.Key, t.Kind)
		}
	}
	if m.Limits.RequestsPerSecond <= 0 || m.Limits.Burst <= 0 || m.Limits.Concurrency <= 0 || m.Limits.Pagination == "" {
		fail("limits must set a rate, burst, concurrency and pagination style")
	}
	mapped := make(map[Code]bool, len(Codes))
	for _, r := range m.Errors {
		if !r.Code.Valid() {
			fail("error rule %q maps to %q, outside the closed set", r.Match, r.Code)
		}
		if !strings.HasPrefix(r.Match, "http:") && !strings.HasPrefix(r.Match, "vendor:") {
			fail("error rule match %q must start with http: or vendor:", r.Match)
		}
		mapped[r.Code] = true
	}
	for _, c := range Codes {
		if !mapped[c] {
			fail("errors map has no rule producing %s", c)
		}
	}
	if len(m.Templates) == 0 {
		fail("at least one starter template is required")
	}
	tools := make(map[string]bool, len(m.Tools))
	for _, t := range m.Tools {
		if !toolPattern.MatchString(t.Name) || strings.TrimSpace(t.Description) == "" {
			fail("tool %q needs an app.verb name and a description", t.Name)
		}
		if tools[t.Name] {
			fail("tool %q declared twice", t.Name)
		}
		tools[t.Name] = true
		if _, ok := m.EffectOf(t.Object, t.Operation, t.Call); !ok {
			fail("tool %q names an operation the manifest does not offer", t.Name)
		}
	}
	for _, t := range m.Templates {
		if !idPattern.MatchString(t.ID) || t.Name == "" || t.Description == "" {
			fail("template %q needs a snake_case id, a name and a description", t.ID)
		}
		if t.Kind != TemplateAction && t.Kind != TemplateAutomation {
			fail("template %q kind %q is not action or automation", t.ID, t.Kind)
		}
		var doc map[string]any
		if err := json.Unmarshal(t.Graph, &doc); err != nil {
			fail("template %q graph is not a JSON object", t.ID)
		}
	}
	return errors.Join(errs...)
}

func (m Manifest) validateAuth() []error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("connector %s: "+format, append([]any{m.ID}, args...)...))
	}
	switch m.Auth.Kind {
	case AuthOAuth2:
		o := m.Auth.OAuth2
		if o == nil || o.Provider == "" || o.AuthorizeURL == "" || o.TokenURL == "" || len(o.Scopes) == 0 {
			fail("oauth2 auth needs a provider, authorize and token URLs, and scopes")
			break
		}
		for _, s := range o.Scopes {
			if s.Name == "" || s.Purpose == "" {
				fail("oauth2 scope %q needs a plain-language purpose", s.Name)
			}
		}
	case AuthAPIToken, AuthBasic:
		if len(m.Auth.Fields) == 0 {
			fail("%s auth needs guided-form fields", m.Auth.Kind)
		}
	case AuthBroker:
		if m.Auth.Broker == nil || m.Auth.Broker.Toolkit == "" {
			fail("broker auth needs a toolkit")
		}
	default:
		fail("auth kind %q is not oauth2, api_token, basic or broker", m.Auth.Kind)
	}
	for _, f := range m.Auth.Fields {
		if !idPattern.MatchString(f.Key) || f.Label == "" {
			fail("auth field %q needs a snake_case key and a label", f.Key)
		}
	}
	return errs
}

func (m Manifest) validateObject(o Object) []error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("connector %s object %s: "+format, append([]any{m.ID, o.Name}, args...)...))
	}
	if !idPattern.MatchString(o.Name) || o.Label == "" {
		fail("needs a snake_case name and a label")
	}
	if len(o.Operations) == 0 {
		fail("offers no operations")
	}
	writes := false
	for _, op := range o.Operations {
		switch op {
		case OpLookup:
		case OpCreate, OpUpdate, OpDelete:
			writes = true
			v, ok := o.Verify[op]
			if !ok || v.Operation == "" || v.By == "" {
				fail("write %s has no verify template", op)
			}
			if e := o.Effects[op]; !e.Valid() || e == EffectRead {
				fail("write %s needs an effect type other than read", op)
			}
		default:
			fail("operation %q is not lookup, create, update or delete", op)
		}
	}
	switch o.Idempotency.Strategy {
	case IdempotencyExternalID, IdempotencyLookupBeforeCreate, IdempotencyStoreClaimed, IdempotencyNatural:
	default:
		if writes {
			fail("writes need an idempotency strategy")
		}
	}
	if writes && o.Idempotency.Notes == "" {
		fail("idempotency strategy must be documented in notes")
	}
	if len(o.Fields) == 0 && !o.Dynamic {
		fail("declares no fields and is not dynamic")
	}
	errs = append(errs, validateFields(m.ID, "object "+o.Name, o.Fields)...)
	return errs
}

func validateFields(connector, where string, fields []Field) []error {
	var errs []error
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if !idPattern.MatchString(f.Key) || f.Label == "" || f.Type == "" {
			errs = append(errs, fmt.Errorf("connector %s %s: field %q needs a snake_case key, a label and a type", connector, where, f.Key))
		}
		if !slices.Contains(Roles, f.Role) {
			errs = append(errs, fmt.Errorf("connector %s %s: field %q role %q is not one of %v", connector, where, f.Key, f.Role, Roles))
		}
		if seen[f.Key] {
			errs = append(errs, fmt.Errorf("connector %s %s: field %q declared twice", connector, where, f.Key))
		}
		seen[f.Key] = true
	}
	return errs
}
