package browserbind

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

// TestPageReasonerLive puts one real observation in front of the real browser
// model and records what it chooses, so prompt changes are judged against the
// model's actual behavior. It runs only with OPENROUTER_LIVE_KEY set, since it
// spends model tokens. BROWSER_LIVE_MODEL overrides the model.
func TestPageReasonerLive(t *testing.T) {
	key := os.Getenv("OPENROUTER_LIVE_KEY")
	if key == "" {
		t.Skip("OPENROUTER_LIVE_KEY not set")
	}
	model := os.Getenv("BROWSER_LIVE_MODEL")
	if model == "" {
		model = "deepseek/deepseek-v4.1-flash"
	}
	order, err := openrouter.ParseProviderOrder(openrouter.DefaultProviderOrder)
	if err != nil {
		t.Fatal(err)
	}
	drv, err := openrouter.New(key,
		openrouter.WithModelFeatures(map[string][]modeldriver.Feature{model: {modeldriver.FeatureTools, modeldriver.FeatureVision}}),
		openrouter.WithProviderOrder(order))
	if err != nil {
		t.Fatal(err)
	}
	reg := modeldriver.NewRegistry()
	reg.Register("openrouter", drv)
	r := newReasoner(reg)

	start := "https://fixtures.example/layout-shift.html"
	obs := browser.Observation{
		SnapshotID: "s2", URL: start, Title: "Layout shift", Settled: true,
		Tabs: []browser.Tab{{ID: "t1", URL: start, Active: true}},
		Tree: strings.Join([]string{
			`- main [ref=e2]`,
			`  - heading "Your cart" [level=1] [ref=e3]`,
			`  - generic [ref=e4]`,
			`    - generic [ref=e5]: "Sale ends soon"`,
			`    - button "Cancel subscription" [ref=e6]`,
			`  - button "Place order" [ref=e7]`,
			`  - paragraph [ref=e8]: "Total: $40.00"`,
		}, "\n"),
	}
	// The second objective is the one the planner actually wrote on staging;
	// under it the model spent its first five steps waiting and screenshotting.
	objectives := map[string]string{
		"plain": `Open ` + start + ` and click the "Place order" button. Tell me what happened.`,
		"staging": `Open ` + start + ` in a browser. Wait for the page to settle (wait for any layout shifts to stop, e.g. a couple seconds of stability). ` +
			`Then locate the "Place order" button, record its bounding box/position over time so you can report whether it moved, and click it with a real user click. ` +
			`Report: any navigation, message, error, confirmation, or visible change after the click; whether the button shifted position before the click landed; ` +
			`and whether the element actually clicked was the intended "Place order" button. Return the final URL and any post-click page text or dialog observed.`,
	}
	// The second turn under the staging objective, after the wait it asked
	// for: this is where the run went on to screenshot instead of clicking.
	waited := []stepRecord{{Kind: toolWaitFor, URLBefore: start, index: 1, outcome: outcomeUnchanged}}
	looked := []stepRecord{{Kind: toolLook, URLBefore: start, index: 1, outcome: outcomeUnchanged}}
	objectives["staging-turn2"] = objectives["staging"]
	objectives["staging-after-look"] = objectives["staging"]
	for label, objective := range objectives {
		run := newRunView("openrouter/" + model)
		run.Objective, run.StartURL = objective, start
		in := pageDecideInput{run: run, obs: obs, vision: true}
		switch label {
		case "staging-turn2":
			in.history = waited
		case "staging-after-look":
			in.history = looked
		}
		t.Logf("[%s] SYSTEM:\n%s\nUSER:\n%s", label, pageSystemPrompt(in), pageObservationText(in))
		counts := map[string]int{}
		for i := range 5 {
			comp, err := r.complete(context.Background(), run, pageSystemPrompt(in),
				[]modeldriver.ContentPart{{Type: modeldriver.PartText, Text: pageObservationText(in)}}, pageToolsFor(nil, true))
			if err != nil {
				t.Fatalf("[%s] sample %d: %v", label, i, err)
			}
			calls, _ := json.Marshal(comp.ToolCalls)
			t.Logf("[%s] sample %d: text=%q calls=%s", label, i, truncate(comp.Text, 200), calls)
			counts[parsePageDecision(comp).page.tool]++
		}
		t.Logf("[%s] choices: %v", label, counts)
	}
}
