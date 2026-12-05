package recipebind

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// journalLedger is the durable ledger: the steps earlier drives journaled,
// plus this drive's steps buffered until a flush point. Every write goes
// through the operation's fence, so a driver that lost its lease journals
// nothing.
type journalLedger struct {
	store   *storage.Store
	h       *operation.Handle
	steps   map[int]storage.RecipeStep
	pending []storage.RecipeStep
}

var _ ledger = (*journalLedger)(nil)

func newJournalLedger(store *storage.Store, h *operation.Handle, recorded []storage.RecipeStep) *journalLedger {
	steps := make(map[int]storage.RecipeStep, len(recorded))
	for _, st := range recorded {
		steps[st.Seq] = st
	}
	return &journalLedger{store: store, h: h, steps: steps}
}

func (l *journalLedger) recorded(seq int) (storage.RecipeStep, bool) {
	st, ok := l.steps[seq]
	return st, ok
}

func (l *journalLedger) record(st storage.RecipeStep) {
	l.steps[st.Seq] = st
	l.pending = append(l.pending, st)
}

func (l *journalLedger) take() []storage.RecipeStep {
	out := l.pending
	l.pending = nil
	return out
}

func (l *journalLedger) buffered() int { return len(l.pending) }

// flush journals the buffered steps in one fenced write: the batched
// observation of everything the firing read and computed since the last one.
func (l *journalLedger) flush(ctx context.Context) error {
	if len(l.pending) == 0 {
		return nil
	}
	if err := l.store.AppendRecipeSteps(ctx, l.h.Op().ID, storage.OpFence{Token: l.h.LeaseToken()}, l.pending); err != nil {
		return err
	}
	l.pending = nil
	return nil
}
