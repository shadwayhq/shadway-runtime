package service

import (
	"context"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	// maxUsedIn and maxChanges bound what one action's page reads.
	maxUsedIn  = 20
	maxChanges = 50
)

// ActionRead is one of the workspace's actions as the Actions page reads it.
// UsedIn and Changes are read for one action only.
type ActionRead struct {
	Action  storage.WorkspaceAction
	Title   string
	Group   string
	Runs    storage.ActionRuns
	UsedIn  []storage.ActionJobUse
	Changes []storage.ActionChange
}

// ActionPage is one page of a workspace's actions. Next is the cursor of the
// page after it, empty on the last page.
type ActionPage struct {
	Actions []ActionRead
	Next    string
}

// Actions lists the workspace's own actions, newest first, with their runs,
// resuming after the action whose id is after. A workspace has tens of
// actions, not thousands, so the page is cut from the whole list.
func (s *Recipes) Actions(ctx context.Context, orgID, mode string, limit int, after string) (ActionPage, error) {
	actions, err := s.store.ListWorkspaceActions(ctx, orgID, mode, "")
	if err != nil {
		return ActionPage{}, err
	}
	if after != "" {
		i := slices.IndexFunc(actions, func(a storage.WorkspaceAction) bool { return a.ID == after })
		if i < 0 {
			return ActionPage{}, ErrInvalidCursor
		}
		actions = actions[i+1:]
	}
	var page ActionPage
	if len(actions) > limit {
		actions = actions[:limit]
		page.Next = actions[limit-1].ID
	}
	runs, err := s.store.ActionRunStats(ctx, orgID, mode, "")
	if err != nil {
		return ActionPage{}, err
	}
	page.Actions = make([]ActionRead, len(actions))
	for i, a := range actions {
		page.Actions[i] = readAction(a, runs[a.ID])
	}
	return page, nil
}

// Action reads one of the workspace's actions with the jobs that ran it and
// its changes.
func (s *Recipes) Action(ctx context.Context, orgID, mode, capabilityID string) (ActionRead, error) {
	actions, err := s.store.ListWorkspaceActions(ctx, orgID, mode, capabilityID)
	if err != nil {
		return ActionRead{}, err
	}
	if len(actions) == 0 {
		return ActionRead{}, storage.ErrNotFound
	}
	runs, err := s.store.ActionRunStats(ctx, orgID, mode, capabilityID)
	if err != nil {
		return ActionRead{}, err
	}
	out := readAction(actions[0], runs[capabilityID])
	if out.UsedIn, err = s.store.ActionRunsByJob(ctx, capabilityID, orgID, mode, maxUsedIn); err != nil {
		return ActionRead{}, err
	}
	if out.Changes, err = s.store.ListActionChanges(ctx, capabilityID, orgID, mode, maxChanges); err != nil {
		return ActionRead{}, err
	}
	return out, nil
}

func readAction(a storage.WorkspaceAction, runs storage.ActionRuns) ActionRead {
	title := a.Title
	if title == "" {
		title = ActionTitle(a.Name)
	}
	return ActionRead{Action: a, Title: title, Group: ActionGroup(a.Name), Runs: runs}
}

// ActionTitle reads a title from an action's name for an action published
// without one: "scheduling.book_interview" reads "Book interview".
func ActionTitle(name string) string {
	return sentence(name[strings.IndexByte(name, '.')+1:])
}

// ActionGroup is the kind of work an action does, from its name's first part:
// "email_and_documents.send_follow_up" is in "Email and documents".
func ActionGroup(name string) string {
	area, _, _ := strings.Cut(name, ".")
	return sentence(area)
}

// sentence turns name parts into words in sentence case.
func sentence(part string) string {
	words := strings.Join(strings.FieldsFunc(part, func(r rune) bool { return r == '_' || r == '.' }), " ")
	if words == "" {
		return ""
	}
	return strings.ToUpper(words[:1]) + words[1:]
}
