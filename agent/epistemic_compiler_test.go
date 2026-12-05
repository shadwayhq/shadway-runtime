package agent

import (
	"os"
	"testing"
)

// TestEpistemicCompilerLeavesBaseUntouched proves the wrapper adds nothing when
// the case has no epistemic state: a task that never uses the resolver gets the
// exact DefaultCompiler prompt, byte for byte.
func TestEpistemicCompilerLeavesBaseUntouched(t *testing.T) {
	task, st := goldenTask(), goldenState()
	trigger := Trigger{Kind: TriggerTimer, Wake: 1}

	base, err := DefaultCompiler{}.Compile(task, st, trigger)
	if err != nil {
		t.Fatalf("default compile: %v", err)
	}
	got, err := EpistemicCompiler{}.Compile(task, st, trigger)
	if err != nil {
		t.Fatalf("epistemic compile: %v", err)
	}
	if got.System != base.System {
		t.Fatalf("empty staging changed the prompt:\n--- default ---\n%s\n--- epistemic ---\n%s", base.System, got.System)
	}
}

// TestEpistemicCompilerRendersBrief renders a case with an issue that got a
// reply but no answer, two assertions of different strength, and one open
// disconfirming need, then compares the brief to a golden. The wrong-issue
// detector line is the point: response_received must read as "replied but has
// not answered", never as answered.
func TestEpistemicCompilerRendersBrief(t *testing.T) {
	st := State{
		Staging: EpistemicStaging{
			Issues: []Issue{
				{ID: "iss_1", Question: "Do I personally owe $7,401.49?", State: IssueResponseReceived, AskedOf: "cpt_nelson"},
				{ID: "iss_2", Question: "Was my scholarship reversed?", State: IssueAnswered, AskedOf: "cpt_finaid"},
			},
			Assertions: []Assertion{
				{ID: "asr_1", Status: StatusEstablished, Statement: "The registration agreement has no express repayment clause", Class: ClaimContractualTerm},
				{ID: "asr_2", Status: StatusDisputed, Statement: "The balance owed is $7,401.49", Class: ClaimAccountState},
			},
			Needs: []InformationNeed{
				{Question: "Find UIC's withdrawal and clawback policy", Disconfirming: true, Status: NeedOpen},
				{Question: "Already answered, must not render", Status: NeedSatisfied},
			},
		},
	}

	got := renderCaseBrief(st)
	want, err := os.ReadFile("testdata/golden_case_brief.txt")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if got != string(want) {
		t.Fatalf("brief mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}
