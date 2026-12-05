// Package threads is chat with Shadway, served by the runtime: a person
// describes a job, Shadway drafts it, the person starts it, and the thread then
// follows the job, narrating what happens and taking follow-ups. It calls the
// runtime's services in process; there is no forwarded token and no second
// database.
//
// A reply streams from memory. The thread row records it twice, when the
// message is accepted and when the reply finishes, and never per token, so a
// reply outlives a dropped connection but not the process running it; a
// person resending the message restarts a reply its process lost.
package threads

import (
	"time"
)

// Message is one transcript entry as the model and the wire see it.
type Message struct {
	ReplyTo string `json:"replyTo,omitempty"`
	ID      string `json:"id"`
	Seq     int    `json:"seq"`
	Role    string `json:"role"`
	// Kind separates a reply ("message") from an update on the running job.
	// It stays out of the prompt: the model reads both as what Shadway said.
	Kind      string    `json:"-"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt"`
}

// Summary is the job card a person reviews before Start: the draft in plain
// words, with what Start authorizes and what still comes back to them.
type Summary struct {
	Title        string   `json:"title"`
	Objective    string   `json:"objective"`
	AgentName    string   `json:"agentName"`
	Capabilities []string `json:"capabilities"`
	CanDo        []string `json:"canDo"`
	AsksBefore   []string `json:"asksBefore"`
	DoneWhen     string   `json:"doneWhen"`
	// Apps, Connect and Due are the draft's, for the start card.
	Apps    []string `json:"apps,omitempty"`
	Connect []string `json:"connect,omitempty"`
	Due     string   `json:"due,omitempty"`
	// Mailbox is the connected mailbox delegation will grant, or nil.
	Mailbox *ConnectedMailbox `json:"mailbox,omitempty"`
}

// Draft is the configuration the model edits, open questions included.
type Draft struct {
	Title        string   `json:"title"`
	Objective    string   `json:"objective"`
	Instructions string   `json:"instructions"`
	Capabilities []string `json:"capabilities"`
	// Apps and Effects are the connected apps the job needs and the kinds of
	// change it needs to make in them. They only ever narrow: at Start the
	// runtime keeps the apps still connected, and the job can change nothing
	// else in any app. See launchRequests.
	Apps     []string `json:"apps,omitempty"`
	Effects  []string `json:"effects,omitempty"`
	Guidance []string `json:"guidance"`
	DoneWhen string   `json:"doneWhen"`
	Missing  []string `json:"missing"`
	// Connect are apps the job needs that the workspace has not connected;
	// the person connects them on the start card, and Start adds the ones
	// connected by then. Due is the date the person said the job must be
	// done by, as YYYY-MM-DD, or empty.
	Connect []string `json:"connect,omitempty"`
	Due     string   `json:"due,omitempty"`
}

// command is a change a steer makes to the running job: the exact request
// execute sends to the mandate service.
type command struct {
	Kind      string
	MandateID string
	Body      []byte
}

// launch is what a Start reserved before creating anything: the draft
// revision it launches and the ids of the agent and mandate it will create.
// A retried Start reuses them, so it finishes the first attempt's work
// rather than starting a second job.
type launch struct {
	Revision  int    `json:"revision"`
	AgentID   string `json:"agent_id"`
	MandateID string `json:"mandate_id"`
}
