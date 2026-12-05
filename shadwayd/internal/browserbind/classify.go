package browserbind

import (
	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
)

// EffectClass is the semantic consequence class of a raw browser act, decided
// before dispatch and independently of the reasoner. It is a property of what the
// act does to the world, not of the UI control's role: a button labelled "Next" is
// navigation, a button labelled "Place order" is financial. The classify decision
// table decides it (see Classify in judgeclass.go); the commit barrier dispatches
// the free classes directly and routes the rest through the effect guard.
type EffectClass int

const (
	// ClassReadNavigation views, opens, searches, filters, or moves through a page.
	// It changes no world state and dispatches freely.
	ClassReadNavigation EffectClass = iota
	// ClassFormPreparation fills a field without submitting it. It stages input the
	// operator can still change or abandon, so it dispatches freely.
	ClassFormPreparation
	// ClassReversibleWrite saves a draft or flips a preference: a real but low-stakes
	// change the operator can undo.
	ClassReversibleWrite
	// ClassExternalCommunication sends a message to a third party: an email, a reply,
	// a submitted message. The recipient sees it, so it cannot be taken back.
	ClassExternalCommunication
	// ClassCommitment accepts, enrolls, agrees, or signs: a binding decision made on
	// the principal's behalf.
	ClassCommitment
	// ClassFinancial pays, purchases, transfers, or adds a payment method. It moves or
	// authorizes money.
	ClassFinancial
	// ClassDestructive cancels, deletes, terminates, or removes: an act that destroys
	// state or a relationship.
	ClassDestructive
	// ClassPotentiallyConsequential is the fail-closed default: the act could not be
	// resolved to a free class and might change the world, so it is gated rather than
	// dispatched freely. It is closed on authority, not on progress.
	ClassPotentiallyConsequential
)

// RequiresCommit reports whether an act of this class must be preceded by a matching
// commit proposal that cleared the guard. Only the two free classes dispatch without
// one.
func (c EffectClass) RequiresCommit() bool {
	return c != ClassReadNavigation && c != ClassFormPreparation
}

// Consequence is the floor an act of this class carries into the guard, so the
// deterministic gate assesses a purchase as financial and a cancellation as
// destructive without re-deriving the class.
func (c EffectClass) Consequence() shadway.ConsequenceLevel {
	switch c {
	case ClassFinancial, ClassCommitment, ClassDestructive:
		return shadway.ConsequenceHigh
	case ClassExternalCommunication, ClassPotentiallyConsequential:
		return shadway.ConsequenceModerate
	case ClassReversibleWrite:
		return shadway.ConsequenceLow
	default:
		return shadway.ConsequenceNone
	}
}

// String names the class for logs and the message the reasoner is told when an act
// is refused for lack of a commit.
func (c EffectClass) String() string {
	switch c {
	case ClassReadNavigation:
		return "read_navigation"
	case ClassFormPreparation:
		return "form_preparation"
	case ClassReversibleWrite:
		return "reversible_write"
	case ClassExternalCommunication:
		return "external_communication"
	case ClassCommitment:
		return "commitment"
	case ClassFinancial:
		return "financial"
	case ClassDestructive:
		return "destructive"
	default:
		return "potentially_consequential"
	}
}

// ActEvidence is the normalized evidence the classifier decides from. Kind is the
// raw act reduced to a small vocabulary; the driver maps the reasoner's own act
// names onto it. Text is the act's typed text or target label; Element is the
// inspected control at the act's point (zero and unavailable when no backend could
// inspect it); URL is the current page; Subgoal is the operation's current objective.
type ActEvidence struct {
	Kind    string
	Text    string
	Element browser.ElementInfo
	URL     string
	Subgoal string
}

// Normalized act kinds the classifier reasons over.
const (
	ActClick      = "click"
	ActType       = "type"
	ActSelect     = "select"
	ActKey        = "key"
	ActNavigate   = "navigate"
	ActScroll     = "scroll"
	ActMove       = "move"
	ActWait       = "wait"
	ActScreenshot = "screenshot"
)
