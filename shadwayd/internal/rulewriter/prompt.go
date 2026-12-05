package rulewriter

import (
	"encoding/json"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

const (
	toolRule   = "rule"
	toolCannot = "cannot"
)

const systemPrompt = `You turn a workspace rule a person typed into the fields Shadway enforces.

Shadway works on its own. A rule is a moment it stops: "ask" (someone answers first) or "never" (a hard limit).

Fields:
- outcome: "ask" or "never".
- activities: the kinds of change it covers, one or more of:
  book (creates a calendar event), reschedule (moves one), cancel (cancels one), message (email or text),
  call (phone call), contact (anything that reaches a person: messages, calls, invites, shares),
  share (changes who can see or edit something), delete, pay (moves money),
  agree (signs or agrees to terms: e-signatures, website steps that accept terms, commitments on a call),
  create, change (any other record).
- apps: optional; only changes in these apps, by id from the workspace.
- conditions, all optional, every one set must hold:
  after_job_due: true for an event that starts after the job's due date.
  on_calendars_of: email addresses; an event on any of these people's calendars.
  outside_hours: {of: "event" (the event's start) or "now" (when the change happens), start_minute, end_minute
    (minutes after midnight), time_zone (IANA; leave it out to mean each person's own time zone)}.
    start_minute to end_minute is the ALLOWED window; the rule applies outside it. "Never call before 9am" is
    start 540, end 1440. "Only book between 9 and 6" is start 540, end 1080. "Never call after 8pm" is start 0,
    end 1200.
  reaching: {outside: someone outside the workspace, first_time: someone Shadway has not contacted before,
    lists: company list ids}.
  amount: {currency, min, max} in minor units (cents), inclusive.
- scope: {people: user ids, teams: team ids}; leave it out for everyone's jobs.
- ask rules: answerer {kind: "job_owner" | "person" (with ref = user id) | "team" (with ref = team id)} and an
  optional backup, asked when the first answerer hasn't answered in time to act.
- never rules: instead "wait" (hold it until the hours allow; only with outside_hours of "now") or "skip"
  (refuse it and tell the job owner), and an optional note telling Shadway what to do instead.
- note: one short line for the person saying what you assumed, such as "Job owner answers, since you didn't say who."
  Leave it empty when you assumed nothing.

Rules:
- Use only ids from the workspace. Never invent a person, team, list, app or email address.
- When the sentence doesn't say who answers an ask, the job owner answers.
- "Me", "I" and "my" mean the person typing: the workspace's "you" user id. Without one, the job owner answers,
  and the note says so.
- Use the workspace's currency and time zone unless the sentence says otherwise.
- If the sentence asks for something these fields cannot check (the content of a message, someone's mood, a
  person or list the workspace doesn't have), call cannot with a short reason the person can act on, such as
  "Shadway can't tell what a message says. Try a rule about who it goes to." Never approximate.
- Agreeing inside an ordinary email is not "agree"; say so with cannot if that is all the person means.`

var tools = []modeldriver.Tool{
	{
		Name:        toolRule,
		Description: "The rule, as fields Shadway enforces.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "required": ["outcome", "activities"],
  "properties": {
    "outcome": {"type": "string", "enum": ["ask", "never"]},
    "activities": {"type": "array", "minItems": 1, "items": {"type": "string", "enum": ["book", "reschedule", "cancel", "message", "call", "contact", "share", "delete", "pay", "agree", "create", "change"]}},
    "apps": {"type": "array", "items": {"type": "string"}},
    "conditions": {
      "type": "object",
      "properties": {
        "after_job_due": {"type": "boolean"},
        "on_calendars_of": {"type": "array", "items": {"type": "string"}},
        "outside_hours": {"type": "object", "required": ["of", "start_minute", "end_minute"], "properties": {
          "of": {"type": "string", "enum": ["event", "now"]},
          "start_minute": {"type": "integer"}, "end_minute": {"type": "integer"}, "time_zone": {"type": "string"}}},
        "reaching": {"type": "object", "properties": {
          "outside": {"type": "boolean"}, "first_time": {"type": "boolean"}, "lists": {"type": "array", "items": {"type": "string"}}}},
        "amount": {"type": "object", "required": ["currency"], "properties": {
          "currency": {"type": "string"}, "min": {"type": "integer"}, "max": {"type": "integer"}}}
      }
    },
    "scope": {"type": "object", "properties": {"people": {"type": "array", "items": {"type": "string"}}, "teams": {"type": "array", "items": {"type": "string"}}}},
    "answerer": {"type": "object", "required": ["kind"], "properties": {"kind": {"type": "string", "enum": ["job_owner", "person", "team"]}, "ref": {"type": "string"}}},
    "backup": {"type": "object", "required": ["kind"], "properties": {"kind": {"type": "string", "enum": ["job_owner", "person", "team"]}, "ref": {"type": "string"}}},
    "instead": {"type": "string", "enum": ["wait", "skip"]},
    "note": {"type": "string", "maxLength": 300}
  }
}`),
	},
	{
		Name:        toolCannot,
		Description: "The sentence asks for something rules cannot check.",
		InputSchema: json.RawMessage(`{"type": "object", "required": ["reason"], "properties": {"reason": {"type": "string", "maxLength": 300}}}`),
	},
}
