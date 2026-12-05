package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ledger"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// runTrace renders one mandate's complete decision record for an operator:
// per wake, what the model was shown (the compiled context), what it said
// back (the inference entry, prose and reasoning included), what it proposed,
// and what the gateway ruled. It reads the ledger and compiled_contexts tables
// directly — this is the operator-side view of material that is deliberately
// absent from the public API and the event stream, so it lives in the CLI
// behind database access, not behind an API key.
//
//	shadwayd trace --mandate mnd_… [--prompts] [--full]
//
// --prompts prints each wake's full system prompt and transcript; --full
// prints model prose and reasoning unclipped instead of the first lines.
func runTrace(args []string) error {
	flags := flag.NewFlagSet("trace", flag.ContinueOnError)
	mandateID := flags.String("mandate", "", "mandate id (mnd_…)")
	prompts := flags.Bool("prompts", false, "print each wake's full compiled prompt")
	full := flags.Bool("full", false, "print model prose and reasoning in full")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *mandateID == "" {
		return errors.New("trace: --mandate is required")
	}
	dsn := os.Getenv("SHADWAYD_APP_DATABASE_URL")
	if dsn == "" {
		return errors.New("trace: SHADWAYD_APP_DATABASE_URL is required")
	}

	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("trace: open store: %w", err)
	}
	defer store.Close()

	entries, err := store.ListLedgerByMandate(ctx, *mandateID)
	if err != nil {
		return fmt.Errorf("trace: %w", err)
	}
	contexts, err := store.ListCompiledContextsByMandate(ctx, *mandateID)
	if err != nil {
		return fmt.Errorf("trace: %w", err)
	}
	if len(entries) == 0 && len(contexts) == 0 {
		return fmt.Errorf("trace: no record for %s", *mandateID)
	}
	writeTrace(os.Stdout, *mandateID, entries, contexts, traceOptions{prompts: *prompts, full: *full})
	return nil
}

type traceOptions struct {
	prompts bool
	full    bool
}

// traceLine is one row of the merged record. Contexts and ledger entries are
// recorded by different steps and carry no shared sequence, so the view
// merges them by time; within a wake the context precedes the inference it
// produced, which precedes the actions it proposed.
type traceLine struct {
	at      time.Time
	context *agent.CompiledContext
	entry   *ledger.Entry
}

func writeTrace(w io.Writer, mandateID string, entries []ledger.Entry, contexts []agent.CompiledContext, o traceOptions) {
	lines := make([]traceLine, 0, len(entries)+len(contexts))
	for i := range contexts {
		lines = append(lines, traceLine{at: contexts[i].At, context: &contexts[i]})
	}
	for i := range entries {
		lines = append(lines, traceLine{at: entries[i].At, entry: &entries[i]})
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].at.Before(lines[j].at) })

	fmt.Fprintf(w, "mandate %s — %d inference call(s), %d action(s), %d wake(s) recorded\n",
		mandateID, count(entries, ledger.KindInferenceCompleted), count(entries, ledger.KindActionExecuted), len(contexts))
	task := ""
	for _, l := range lines {
		if id := lineTask(l); id != task {
			task = id
			fmt.Fprintf(w, "\nrun task %s\n", task)
		}
		switch {
		case l.context != nil:
			writeContext(w, l.context, o)
		case l.entry != nil:
			writeEntry(w, l.entry, o)
		}
	}
}

func lineTask(l traceLine) string {
	if l.context != nil {
		return l.context.TaskID
	}
	return l.entry.TaskID
}

func writeContext(w io.Writer, cc *agent.CompiledContext, o traceOptions) {
	fmt.Fprintf(w, "\n  wake %d  %s  trigger=%s\n", cc.Wake, cc.At.Format(time.RFC3339), cc.Trigger.Kind)
	fmt.Fprintf(w, "    shown: system %d chars, %d transcript message(s)\n", len(cc.Prompt.System), len(cc.Prompt.Messages))
	if !o.prompts {
		return
	}
	fmt.Fprintf(w, "    ── system ──\n%s\n", indent(cc.Prompt.System, "    "))
	for _, m := range cc.Prompt.Messages {
		fmt.Fprintf(w, "    ── %s ──\n%s\n", m.Role, indent(m.Content, "    "))
	}
}

func writeEntry(w io.Writer, e *ledger.Entry, o traceOptions) {
	switch e.Kind {
	case ledger.KindInferenceCompleted:
		u := e.Inference
		if u == nil {
			fmt.Fprintf(w, "    inference #%d (no usage recorded)\n", e.Seq)
			return
		}
		fmt.Fprintf(w, "    model %s → %s", u.RequestedModel, u.Model)
		if u.Provider != "" {
			fmt.Fprintf(w, " via %s", u.Provider)
		}
		fmt.Fprintf(w, "  attempt %d  %d→%d tok  %dms", u.Attempt, u.InputTokens, u.OutputTokens, u.LatencyMillis)
		if u.CostNanoUSD != nil {
			fmt.Fprintf(w, "  $%.6f", float64(*u.CostNanoUSD)/1e9)
		}
		if u.Truncated {
			fmt.Fprint(w, "  TRUNCATED")
		}
		fmt.Fprintln(w)
		if u.Reasoning != "" {
			fmt.Fprintf(w, "      reasoning: %s\n", prose(u.Reasoning, o.full))
		}
		if u.Text != "" {
			fmt.Fprintf(w, "      said: %s\n", prose(u.Text, o.full))
		}
	case ledger.KindInferenceFailed:
		f := e.InferenceFailure
		if f == nil {
			fmt.Fprintf(w, "    inference #%d failed (no detail recorded)\n", e.Seq)
			return
		}
		fmt.Fprintf(w, "    inference #%d FAILED  %s  attempt %d", e.Seq, f.Class, f.Attempt)
		if f.Message != "" {
			fmt.Fprintf(w, "  %s", prose(f.Message, o.full))
		}
		fmt.Fprintln(w)
	case ledger.KindActionReconciled:
		status := ""
		if e.Observation != nil {
			status = string(e.Observation.Status)
		}
		fmt.Fprintf(w, "    reconciled %s → %s\n", e.Action.Name, status)
	case ledger.KindActionDenied:
		fmt.Fprintf(w, "    denied %s → %s", e.Action.Name, verdict(e.Decision.Verdict))
		if e.Decision.Reason != "" {
			fmt.Fprintf(w, " (%s)", e.Decision.Reason)
		}
		fmt.Fprintln(w)
	case ledger.KindActionRejected:
		name := "(unnamed)"
		reason, fields := "", ""
		if e.Rejection != nil {
			if e.Rejection.Proposal.Name != "" {
				name = e.Rejection.Proposal.Name
			}
			reason = e.Rejection.Reason
			if len(e.Rejection.Fields) > 0 {
				fields = " [" + strings.Join(e.Rejection.Fields, ", ") + "]"
			}
		}
		fmt.Fprintf(w, "    rejected %s → %s%s\n", name, reason, fields)
	case ledger.KindLoopNote:
		code, detail := "", ""
		if e.Loop != nil {
			code, detail = e.Loop.Code, e.Loop.Detail
		}
		fmt.Fprintf(w, "    note: %s", code)
		if detail != "" {
			fmt.Fprintf(w, " — %s", prose(detail, o.full))
		}
		fmt.Fprintln(w)
	default:
		if e.Action.Name == "" {
			fmt.Fprintf(w, "    note: %s\n", e.OperationID)
			return
		}
		fmt.Fprintf(w, "    proposed %s → %s", e.Action.Name, verdict(e.Decision.Verdict))
		if e.Decision.Reason != "" {
			fmt.Fprintf(w, " (%s)", e.Decision.Reason)
		}
		if e.ResultRef != "" {
			fmt.Fprintf(w, "  ref %s", e.ResultRef)
		}
		fmt.Fprintln(w)
	}
}

func verdict(v shadway.Verdict) string {
	switch v {
	case shadway.Allow:
		return "allow"
	case shadway.Deny:
		return "deny"
	case shadway.Pause:
		return "pause"
	default:
		return fmt.Sprint(int(v))
	}
}

// prose renders retained model text: in full on request, otherwise the first
// line, so the default view stays a summary rather than a transcript.
func prose(s string, full bool) string {
	s = strings.TrimSpace(s)
	if full {
		return "\n" + indent(s, "        ")
	}
	first, _, more := strings.Cut(s, "\n")
	if len(first) > 200 {
		first, more = first[:200], true
	}
	if more {
		first += " …"
	}
	return first
}

func indent(s, prefix string) string {
	return prefix + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n"+prefix)
}

func count(entries []ledger.Entry, kind string) int {
	n := 0
	for _, e := range entries {
		if e.Kind == kind || (kind == ledger.KindActionExecuted && e.Kind == "" && e.Action.Name != "") {
			n++
		}
	}
	return n
}
