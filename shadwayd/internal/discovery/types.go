// Package discovery is the first-run read that finds jobs Shadway can do for
// a person who just signed up. It reads the company's website and, once the
// person connects Gmail, thirty days of their mail headers; finds the work
// that is stalled on other people with plain rules; and asks a model to turn
// the strongest of it into a few suggested jobs, each of which must cite the
// threads it came from and survive a separate check. Ready-made jobs from a
// fixed library fill the rest of Home, so the page is never empty and never
// shows a job Shadway cannot do.
//
// Message content is read in memory and never stored. A run keeps only its
// conclusions: a profile, the suggested jobs, and counts.
package discovery

import "time"

// State is what Home shows for a run.
type State string

const (
	StateNone    State = "none"
	StateQueued  State = "queued"
	StateRunning State = "running"
	StateDone    State = "done"
	StateFailed  State = "failed"
)

// Stage is how far a run got. A runner that picks up a dead run starts from
// the first stage whose results were not saved.
type Stage string

const (
	StageStart   Stage = "start"
	StageWebsite Stage = "website"
	StageMail    Stage = "mail"
	StageAnalyze Stage = "analyze"
	StageDone    Stage = "done"
)

// Counts is the progress Home shows while the mail is read.
type Counts struct {
	// Emails is how many messages have been read so far.
	Emails int `json:"emails"`
	// Threads is how many conversations with real people were found.
	Threads int `json:"threads"`
	// MailError is set when the mailbox could not be read: "unavailable"
	// when the connection was refused, "partial" when the time budget ran
	// out before every message was read.
	MailError string `json:"mail_error,omitempty"`
	// MailboxRead is the mailbox whose mail produced the found jobs, so a
	// restart that only changes the profile does not read it again.
	MailboxRead string `json:"mailbox_read,omitempty"`
}

// Profile is what the run concluded about the person and where they work.
// Fields are empty when the run could not tell with confidence: Home asks
// rather than guesses.
type Profile struct {
	PersonName     string `json:"person_name,omitempty"`
	Title          string `json:"title,omitempty"`
	Company        string `json:"company,omitempty"`
	CompanySummary string `json:"company_summary,omitempty"`
	Website        string `json:"website,omitempty"`
	// PersonalEmail is true when the address is on a public mail service
	// (gmail.com, outlook.com), so the domain says nothing about the company.
	PersonalEmail bool `json:"personal_email"`
	// WorksForSelf is the person's own answer to "Where do you work?".
	WorksForSelf bool `json:"works_for_self,omitempty"`
	// NeedsWork is true when Home should ask where the person works.
	NeedsWork bool `json:"needs_work"`
	// OpenRoles is the number of open roles the company's careers page
	// lists, when it lists any. It personalizes the interview job.
	OpenRoles int `json:"open_roles,omitempty"`
	// People are the names the person exchanges the most mail with, for
	// mentioning them in a new job. Names only: no addresses are kept.
	People []string `json:"people,omitempty"`
}

// Kind separates a job found in the person's mail from a ready-made one.
type Kind string

const (
	KindFound Kind = "found"
	KindReady Kind = "ready"
)

// Icon is the app or channel a suggested job mostly runs through.
type Icon string

const (
	IconGmail    Icon = "gmail"
	IconCalendar Icon = "calendar"
	IconSheets   Icon = "sheets"
	IconDocs     Icon = "docs"
	IconPhone    Icon = "phone"
)

// Lengths are the only duration phrases a suggestion may use.
var Lengths = []string{"A few days", "About 1 week", "About 2 weeks", "About 3 weeks", "Ongoing"}

// Job is one suggestion on Home.
type Job struct {
	ID     string `json:"id"`
	Kind   Kind   `json:"kind"`
	Title  string `json:"title"`
	Why    string `json:"why"`
	Length string `json:"length"`
	Icon   Icon   `json:"icon"`
	// Prompt is the job as Start sends it to a new thread: what to do, who
	// with, and by when, written so the thread can draft it without asking.
	Prompt string `json:"prompt"`
	// Evidence is the subjects and people of the threads a found job came
	// from, so the thread that starts it knows which conversations to read.
	Evidence []Evidence `json:"evidence,omitempty"`
	Score    float64    `json:"-"`
}

// Evidence is one thread a found job relies on.
type Evidence struct {
	ThreadID string   `json:"thread_id"`
	Subject  string   `json:"subject"`
	People   []string `json:"people"`
}

// View is the run as Home reads it.
type View struct {
	State     State   `json:"state"`
	Stage     Stage   `json:"stage"`
	Counts    Counts  `json:"counts"`
	Profile   Profile `json:"profile"`
	Found     []Job   `json:"found"`
	Ready     []Job   `json:"ready"`
	MailboxID string  `json:"mailbox_id,omitempty"`
	// Mailbox is the one this person connected; nil until they connect one.
	// Only Get fills it.
	Mailbox    *OwnMailbox `json:"mailbox"`
	StartedAt  *time.Time  `json:"started_at,omitempty"`
	FinishedAt *time.Time  `json:"finished_at,omitempty"`
}
