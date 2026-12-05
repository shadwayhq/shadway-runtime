// Package calendar is the Google Calendar connector: events and free/busy.
//
// Objects. event: look up (by id, or in a time range), create, update.
// Extra operation: free_busy.
//
// Idempotency. Google lets the client choose an event's id, so a new event's
// id is derived from the idempotency key (external_id): a replay's insert is
// refused as a duplicate and the existing event is read back. Updates set
// target values and are natural.
//
// Trigger. event_changed polls with Calendar's sync token (incremental sync);
// a 410 re-baselines. Calendar also offers push channels like Drive's; the
// poll is enough for now and is what a push would nudge.
package calendar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
)

// ID is the connector id.
const ID = "google_calendar"

const (
	rps  = 5
	base = "/calendar/v3"
)

// Connector is the Calendar adapter.
type Connector struct {
	o google.Options
	m connectors.Manifest
}

var (
	_ connectors.Connector = (*Connector)(nil)
	_ connectors.Poller    = (*Connector)(nil)
	_ connectors.Tester    = (*Connector)(nil)
)

// New returns the adapter.
func New(o google.Options) *Connector { return &Connector{o: o, m: manifest()} }

// Manifest implements connectors.Connector.
func (c *Connector) Manifest() connectors.Manifest { return c.m }

func fld(key, label string, typ connectors.FieldType, role string, ops ...string) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: role, Operations: ops}
}

func manifest() connectors.Manifest {
	lookup, create, update := connectors.OpLookup, connectors.OpCreate, connectors.OpUpdate
	return connectors.Manifest{
		ID: ID, Name: "Google Calendar", Domain: google.Domain, Family: google.Family, Status: connectors.StatusAvailable,
		Description: "List, create and update Google Calendar events and check free/busy.",
		Auth: google.Auth([]connectors.OAuthScope{
			{Name: "https://www.googleapis.com/auth/calendar.events", Purpose: "Read and change events on your calendars.", Sensitivity: "sensitive"},
			{Name: "https://www.googleapis.com/auth/calendar.calendarlist.readonly", Purpose: "List your calendars.", Sensitivity: "sensitive"},
			{Name: "https://www.googleapis.com/auth/calendar.freebusy", Purpose: "Check when people are free.", Sensitivity: "sensitive"},
		}, "googlecalendar"),
		Scopes:   []connectors.ScopeLevel{{Key: "calendar", Label: "Calendar"}},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataEndpoint, Description: "Calendars are listed live; event fields are fixed."},
		Objects: []connectors.Object{{
			Name: "event", Label: "Calendar event", Operations: []string{lookup, create, update},
			Fields: []connectors.Field{
				connectors.CalendarField(fld("calendar_id", "Calendar", connectors.TypeString, connectors.RoleNone)),
				connectors.Location(fld("event_id", "Event", connectors.TypeString, connectors.RoleRecord, lookup, update)),
				fld("time_min", "From", connectors.TypeDateTime, connectors.RoleNone, lookup),
				fld("time_max", "Until", connectors.TypeDateTime, connectors.RoleNone, lookup),
				fld("summary", "Title", connectors.TypeString, connectors.RoleFreeText, create, update),
				connectors.EventStart(fld("start", "Start", connectors.TypeDateTime, connectors.RoleRecord, create, update)),
				fld("end", "End", connectors.TypeDateTime, connectors.RoleRecord, create, update),
				connectors.EventZone(fld("time_zone", "Time zone", connectors.TypeString, connectors.RoleNone, create, update)),
				fld("location", "Location", connectors.TypeString, connectors.RoleFreeText, create, update),
				fld("description", "Description", connectors.TypeString, connectors.RoleFreeText, create, update),
				fld("attendees", "Attendees", connectors.TypeList, connectors.RoleRecipient, create, update),
				fld("send_updates", "Email attendees", connectors.TypeBoolean, connectors.RoleNone, create, update),
				{Key: "id", Label: "ID", Type: connectors.TypeString, Role: connectors.RoleRecord, ReadOnly: true},
				{Key: "link", Label: "Link", Type: connectors.TypeURL, Role: connectors.RoleNone, ReadOnly: true},
				{Key: "events", Label: "Events", Type: connectors.TypeList, Role: connectors.RoleNone, ReadOnly: true},
				{Key: "count", Label: "Count", Type: connectors.TypeInteger, Role: connectors.RoleNone, ReadOnly: true},
			},
			Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyExternalID, Marker: "event id",
				Notes: "A new event's id is derived from the idempotency key; Google refuses a second insert with the same id and the existing event is returned. Updates are natural."},
			Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate, connectors.OpUpdate: connectors.EffectModify},
			Verify: map[string]connectors.VerifyTemplate{
				create: {Operation: lookup, By: "id", Compare: []string{"summary", "start", "end"}},
				update: {Operation: lookup, By: "id", Compare: []string{"summary", "start", "end"}},
			},
		}},
		Operations: []connectors.Operation{{
			Name: "free_busy", Label: "Check free/busy", Method: http.MethodPost, Path: "/calendar/v3/freeBusy", Idempotent: true, Effect: connectors.EffectRead,
			Fields: []connectors.Field{
				fld("calendars", "Calendars or people", connectors.TypeList, connectors.RoleRecipient),
				fld("time_min", "From", connectors.TypeDateTime, connectors.RoleNone),
				fld("time_max", "Until", connectors.TypeDateTime, connectors.RoleNone),
			},
		}},
		Triggers: []connectors.Trigger{{
			Key: "event_changed", Label: "Event added or changed", Object: "event", Kind: connectors.TriggerPoll,
			Description: "Fires for each new or changed event. Params: calendar_id (default primary).",
			Poll:        connectors.PollSpec{Cursor: "Calendar sync token", PageSize: 250, IntervalSeconds: 600},
		}},
		Limits: google.Limits(rps),
		Errors: google.ErrorRules(),
		Tools: []connectors.Tool{
			{Name: "calendar.find_events", Object: "event", Operation: connectors.OpLookup, Description: "Find calendar events in a time range."},
			{Name: "calendar.create_event", Object: "event", Operation: connectors.OpCreate, Description: "Create a calendar event and invite its attendees."},
			{Name: "calendar.reschedule", Object: "event", Operation: connectors.OpUpdate, Description: "Change or move a calendar event."},
			{Name: "calendar.free_busy", Operation: connectors.OpCall, Call: "free_busy", Description: "Check when people are free or busy."},
		},
		Templates: []connectors.Template{
			{ID: "schedule_site_visit", Name: "Schedule a site visit", Kind: connectors.TemplateAction,
				Description: "Checks attendees' free/busy and creates the event.",
				Graph:       json.RawMessage(`{"version":1,"nodes":[{"id":"busy","type":"connector","connector":"google_calendar","object":"event","operation":"call","params":{"operation":"free_busy"}},{"id":"create","type":"connector","connector":"google_calendar","object":"event","operation":"create"},{"id":"verify","type":"verify","of":"create"}],"edges":[{"from":"busy","to":"create"},{"from":"create","to":"verify"}]}`)},
			{ID: "event_follow_up", Name: "Follow up after meetings", Kind: connectors.TemplateAutomation,
				Description: "When a meeting is added, prepare a follow-up task.",
				Graph:       json.RawMessage(`{"version":1,"trigger":{"connector":"google_calendar","trigger":"event_changed"},"nodes":[{"id":"agent","type":"agent","instructions":"Prepare a follow-up for the meeting."}],"edges":[]}`)},
		},
		Notes: "Calendar scopes are sensitive and need Google app verification. The narrower calendarlist and freebusy scopes are preferred over full calendar access.",
	}
}

func (c *Connector) client(conn connectors.Connection) *rest.Client {
	return google.Client(c.o, conn, google.CalendarHost, rps)
}

type eventWire struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Status  string `json:"status"`
	ETag    string `json:"etag"`
	Link    string `json:"htmlLink"`
	Start   struct {
		DateTime string `json:"dateTime"`
		Date     string `json:"date"`
	} `json:"start"`
	End struct {
		DateTime string `json:"dateTime"`
		Date     string `json:"date"`
	} `json:"end"`
	Attendees []struct {
		Email string `json:"email"`
	} `json:"attendees"`
}

func (e eventWire) out() map[string]any {
	start, end := e.Start.DateTime, e.End.DateTime
	if start == "" {
		start, end = e.Start.Date, e.End.Date
	}
	att := make([]any, 0, len(e.Attendees))
	for _, a := range e.Attendees {
		att = append(att, a.Email)
	}
	return map[string]any{"id": e.ID, "summary": e.Summary, "start": start, "end": end, "attendees": att, "link": e.Link}
}

func calendarID(params map[string]any) string {
	if id := connectors.Str(params, "calendar_id"); id != "" {
		return id
	}
	return "primary"
}

// eventID derives a valid Calendar event id (base32hex, 5 to 1024
// characters) from the connection and idempotency key.
func eventID(conn connectors.Connection, key string) string {
	return "sw" + strings.TrimPrefix(connectors.Marker(conn, key), "sw-")
}

func (c *Connector) get(ctx context.Context, cl *rest.Client, cal, id string) (eventWire, error) {
	var e eventWire
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/calendars/" + google.Seg(cal) + "/events/" + google.Seg(id)}, &e)
	return e, err
}

// Metadata implements connectors.Connector.
func (c *Connector) Metadata(ctx context.Context, conn connectors.Connection, scope connectors.Scope) (connectors.Catalog, error) {
	switch scope.Level {
	case "calendar":
		var out struct {
			Items []struct {
				ID      string `json:"id"`
				Summary string `json:"summary"`
				Role    string `json:"accessRole"`
			} `json:"items"`
		}
		if _, err := c.client(conn).Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/users/me/calendarList"}, &out); err != nil {
			return connectors.Catalog{}, err
		}
		cat := connectors.Catalog{Level: "calendar"}
		for _, it := range out.Items {
			cat.Options = append(cat.Options, connectors.Option{ID: it.ID, Label: it.Summary, Detail: it.Role})
		}
		return cat, nil
	case "":
		var cat connectors.Catalog
		for _, o := range c.m.Objects {
			cat.Objects = append(cat.Objects, connectors.ObjectMeta{Name: o.Name, Label: o.Label, Fields: o.Fields})
		}
		return cat, nil
	}
	return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Unknown scope level %q.", scope.Level)
}

// Do implements connectors.Connector.
func (c *Connector) Do(ctx context.Context, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	if req.Object != "event" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Google Calendar has no object %q.", req.Object)
	}
	cl := c.client(conn)
	switch req.Operation {
	case connectors.OpLookup:
		return c.lookup(ctx, cl, req.Params)
	case connectors.OpCreate:
		return c.create(ctx, cl, conn, req)
	case connectors.OpUpdate:
		return c.update(ctx, cl, conn, req)
	case connectors.OpCall:
		if connectors.Str(req.Params, "operation") == "free_busy" {
			return c.freeBusy(ctx, cl, req.Params)
		}
	}
	return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Google Calendar cannot %s an event.", req.Operation)
}

func (c *Connector) lookup(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	cal := calendarID(params)
	if id := connectors.Str(params, "event_id"); id != "" {
		e, err := c.get(ctx, cl, cal, id)
		if err != nil {
			return connectors.Response{}, err
		}
		return connectors.Response{Output: e.out()}, nil
	}
	tmin, err := connectors.Need(params, "time_min", "The start of the time range")
	if err != nil {
		return connectors.Response{}, err
	}
	tmax, err := connectors.Need(params, "time_max", "The end of the time range")
	if err != nil {
		return connectors.Response{}, err
	}
	var out struct {
		Items []eventWire `json:"items"`
	}
	q := url.Values{"timeMin": {tmin}, "timeMax": {tmax}, "singleEvents": {"true"}, "orderBy": {"startTime"}, "maxResults": {"250"}}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/calendars/" + google.Seg(cal) + "/events", Query: q}, &out); err != nil {
		return connectors.Response{}, err
	}
	list := make([]any, 0, len(out.Items))
	for _, e := range out.Items {
		if e.Status != "cancelled" {
			list = append(list, e.out())
		}
	}
	return connectors.Response{Output: map[string]any{"events": list, "count": len(list)}}, nil
}

func eventBody(params map[string]any) map[string]any {
	body := map[string]any{}
	tz := connectors.Str(params, "time_zone")
	when := func(v string) map[string]any {
		// A bare date makes an all-day event.
		if len(v) == len("2006-01-02") {
			return map[string]any{"date": v}
		}
		m := map[string]any{"dateTime": v}
		if tz != "" {
			m["timeZone"] = tz
		}
		return m
	}
	if v := connectors.Str(params, "summary"); v != "" {
		body["summary"] = v
	}
	if v := connectors.Str(params, "start"); v != "" {
		body["start"] = when(v)
	}
	if v := connectors.Str(params, "end"); v != "" {
		body["end"] = when(v)
	}
	if v := connectors.Str(params, "location"); v != "" {
		body["location"] = v
	}
	if v := connectors.Str(params, "description"); v != "" {
		body["description"] = v
	}
	if _, ok := params["attendees"]; ok {
		var att []any
		for _, a := range connectors.List(params, "attendees") {
			att = append(att, map[string]any{"email": a})
		}
		body["attendees"] = att
	}
	return body
}

func sendUpdates(params map[string]any) string {
	if v, _ := connectors.Bool(params, "send_updates"); v {
		return "all"
	}
	return "none"
}

func (c *Connector) create(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	for _, k := range []string{"summary", "start", "end"} {
		if _, err := connectors.Need(req.Params, k, "The event's "+k); err != nil {
			return connectors.Response{}, err
		}
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	cal, id := calendarID(req.Params), eventID(conn, req.IdempotencyKey)
	existing := func(ctx context.Context) (map[string]any, bool, error) {
		e, err := c.get(ctx, cl, cal, id)
		if connectors.CodeOf(err) == connectors.CodeNotFound {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return e.out(), true, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, existing, func(ctx context.Context) (map[string]any, error) {
		body := eventBody(req.Params)
		body["id"] = id
		var e eventWire
		q := url.Values{"sendUpdates": {sendUpdates(req.Params)}}
		resp, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: base + "/calendars/" + google.Seg(cal) + "/events", Query: q, JSON: body, Accept: []int{http.StatusConflict}}, &e)
		if err != nil {
			return nil, err
		}
		if resp.Status == http.StatusConflict {
			out, ok, err := existing(ctx)
			if err != nil || !ok {
				return nil, connectors.Errorf(connectors.CodeUnknownOutcome, "Google reports the event exists but it could not be read.")
			}
			return out, nil
		}
		return e.out(), nil
	})
}

func (c *Connector) update(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "event_id", "The event")
	if err != nil {
		return connectors.Response{}, err
	}
	body := eventBody(req.Params)
	if len(body) == 0 {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Say what to change.")
	}
	cal := calendarID(req.Params)
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		e, err := c.get(ctx, cl, cal, id)
		if err != nil {
			return nil, false, err
		}
		if len(mismatches(e, req.Params)) == 0 {
			return e.out(), true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var e eventWire
		q := url.Values{"sendUpdates": {sendUpdates(req.Params)}}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPatch, Path: base + "/calendars/" + google.Seg(cal) + "/events/" + google.Seg(id), Query: q, JSON: body}, &e); err != nil {
			return nil, err
		}
		return e.out(), nil
	})
}

func mismatches(e eventWire, params map[string]any) []string {
	out := e.out()
	var mm []string
	for _, k := range []string{"summary", "start", "end"} {
		if want := connectors.Str(params, k); want != "" && !sameInstant(connectors.Str(out, k), want) {
			mm = append(mm, k)
		}
	}
	return mm
}

func sameInstant(got, want string) bool {
	return strings.TrimSuffix(got, "Z") == strings.TrimSuffix(want, "Z") || got == want
}

func (c *Connector) freeBusy(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	cals := connectors.List(params, "calendars")
	if len(cals) == 0 {
		cals = []string{"primary"}
	}
	tmin, err := connectors.Need(params, "time_min", "The start")
	if err != nil {
		return connectors.Response{}, err
	}
	tmax, err := connectors.Need(params, "time_max", "The end")
	if err != nil {
		return connectors.Response{}, err
	}
	items := make([]any, 0, len(cals))
	for _, id := range cals {
		items = append(items, map[string]any{"id": id})
	}
	var out struct {
		Calendars map[string]struct {
			Busy []struct {
				Start string `json:"start"`
				End   string `json:"end"`
			} `json:"busy"`
		} `json:"calendars"`
	}
	body := map[string]any{"timeMin": tmin, "timeMax": tmax, "items": items}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: base + "/freeBusy", JSON: body, Safe: true}, &out); err != nil {
		return connectors.Response{}, err
	}
	schedules := make([]any, 0, len(cals))
	for _, id := range cals {
		busy := make([]any, 0)
		for _, b := range out.Calendars[id].Busy {
			busy = append(busy, map[string]any{"start": b.Start, "end": b.End})
		}
		schedules = append(schedules, map[string]any{"calendar": id, "busy": busy})
	}
	return connectors.Response{Output: map[string]any{"schedules": schedules}}, nil
}

// Verify implements connectors.Connector.
func (c *Connector) Verify(ctx context.Context, conn connectors.Connection, req connectors.Request, prior connectors.Response) (connectors.Observation, error) {
	id := connectors.Str(prior.Output, "id")
	if id == "" {
		id = connectors.Str(req.Params, "event_id")
	}
	e, err := c.get(ctx, c.client(conn), calendarID(req.Params), id)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return connectors.Observation{}, nil
	}
	if err != nil {
		return connectors.Observation{}, err
	}
	if e.Status == "cancelled" {
		return connectors.Observation{}, nil
	}
	mm := mismatches(e, req.Params)
	return connectors.Observation{Found: true, Matches: len(mm) == 0, Mismatches: mm, Output: e.out()}, nil
}

// Poll implements connectors.Poller for event_changed with a sync token.
func (c *Connector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	cl := c.client(conn)
	cal := w.Params["calendar_id"]
	if cal == "" {
		cal = "primary"
	}
	path := base + "/calendars/" + google.Seg(cal) + "/events"
	page := func(q url.Values) ([]eventWire, string, string, error) {
		var out struct {
			Items    []eventWire `json:"items"`
			Next     string      `json:"nextPageToken"`
			NextSync string      `json:"nextSyncToken"`
		}
		_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: path, Query: q}, &out)
		return out.Items, out.Next, out.NextSync, err
	}
	baseline := func() (connectors.PollResult, error) {
		q := url.Values{"maxResults": {"250"}, "showDeleted": {"true"}}
		for range 40 {
			_, next, sync, err := page(q)
			if err != nil {
				return connectors.PollResult{}, err
			}
			if sync != "" {
				return connectors.PollResult{Cursor: sync}, nil
			}
			if next == "" {
				break
			}
			q.Set("pageToken", next)
		}
		return connectors.PollResult{}, connectors.Errorf(connectors.CodeUnavailable, "Google did not return a sync point for the calendar.")
	}
	if cursor == "" {
		return baseline()
	}
	// A cursor is a sync token, or "p:<page token>" part way through the
	// pages of one incremental sync.
	q := url.Values{"syncToken": {cursor}, "maxResults": {"250"}}
	if token, ok := strings.CutPrefix(cursor, "p:"); ok {
		q = url.Values{"pageToken": {token}, "maxResults": {"250"}}
	}
	items, next, sync, err := page(q)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		// 410 Gone: the sync token expired; take a new baseline.
		return baseline()
	}
	if err != nil {
		return connectors.PollResult{}, err
	}
	res := connectors.PollResult{Cursor: sync}
	if sync == "" && next != "" {
		res.Cursor, res.More = "p:"+next, true
	}
	for _, e := range items {
		if e.ID == "" || e.Status == "cancelled" {
			continue
		}
		res.Events = append(res.Events, connectors.TriggerEvent{Trigger: w.Trigger, ItemID: e.ID, Key: "evt:" + e.ID + ":" + connectors.Digest(e.ETag), Data: e.out()})
	}
	return res, nil
}

// Test implements connectors.Tester.
func (c *Connector) Test(ctx context.Context, conn connectors.Connection) (connectors.TestResult, error) {
	return google.Test(ctx, c.client(conn), base+"/users/me/calendarList?maxResults=1", "Can't list your calendars. Grant calendar access.")
}
