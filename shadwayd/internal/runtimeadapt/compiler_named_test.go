package runtimeadapt

import (
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/agent"
)

func TestNewCompilerNamed(t *testing.T) {
	t.Parallel()
	task := agent.Task{ID: "mnd_1", Goal: "Pay the invoice."}

	ws, err := NewCompilerNamed("")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ws.Compile(task, agent.State{}, agent.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Messages[0].Content, "<task_contract>") || p.Meta["task_id"] != "mnd_1" {
		t.Fatalf("default compiler should be the working set with the task id stamped: %+v", p.Meta)
	}

	legacy, err := NewCompilerNamed(CompilerTranscript)
	if err != nil {
		t.Fatal(err)
	}
	lp, err := legacy.Compile(task, agent.State{}, agent.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lp.System, "Goal: Pay the invoice.") {
		t.Fatal("the transcript compiler keeps the goal in the system prompt")
	}

	if _, err := NewCompilerNamed("workingset"); err == nil {
		t.Fatal("a misspelled compiler name must fail the boot")
	}
}
