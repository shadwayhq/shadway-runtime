package browserbind

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// cacheAuthority fills the brief's optional authority sections, so a per-turn
// value leaking into any of them would show.
func cacheAuthority() TaskAuthority {
	return TaskAuthority{Prohibitions: []string{"no purchases", "no messages"}, MaxSpendMinor: 5000}
}

// assertStablePrefix checks that consecutive turns sent byte-identical system
// text and tools, marked the system as the end of the cached prefix, and
// carried the step count in the turn's own message instead.
func assertStablePrefix(t *testing.T, reqs []modeldriver.Request) {
	t.Helper()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d, want 2", len(reqs))
	}
	if reqs[0].System != reqs[1].System {
		t.Errorf("system prompt changed between turns:\n%s\n---\n%s", reqs[0].System, reqs[1].System)
	}
	first, err := json.Marshal(reqs[0].Tools)
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(reqs[1].Tools)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Errorf("tools changed between turns:\n%s\n---\n%s", first, second)
	}
	for i, req := range reqs {
		if !req.CacheSystem {
			t.Errorf("turn %d does not mark the system prompt for caching", i)
		}
		if strings.Contains(req.System, "Steps used") {
			t.Errorf("turn %d system prompt carries the step count", i)
		}
		text := req.Messages[0].Parts[0].Text
		if want := "Steps used: " + strconv.Itoa(i+3) + " of 40."; !strings.Contains(text, want) {
			t.Errorf("turn %d observation lacks %q:\n%s", i, want, text)
		}
	}
}

func TestPageReasonerSystemAndToolsStableAcrossTurns(t *testing.T) {
	r, drv := scriptedReasoner(t)
	run := newRunView("test/m")
	run.StartURL = "https://portal.example/login"
	run.ProtectedAliases = []string{"protected.password"}
	run.AllowedDomains = []string{"portal.example"}
	turns := []pageDecideInput{
		{obs: browser.Observation{URL: "https://portal.example/login", Tree: `- button "Sign in" [ref=e1]`, Settled: true}},
		{
			obs:      browser.Observation{URL: "https://portal.example/home", Title: "Home", Tree: `- link "Invoices" [ref=e7]`},
			history:  []stepRecord{{Kind: "click", Target: "e1", URLBefore: "https://portal.example/login"}},
			warning:  "the last action changed nothing",
			pageText: "Welcome back",
		},
	}
	for i, in := range turns {
		in.run, in.authority, in.vision = run, cacheAuthority(), true
		in.run.StepsTaken = i + 3
		if _, err := r.DecidePage(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	assertStablePrefix(t, drv.reqs)
}

func TestReasonerSystemAndToolsStableAcrossTurns(t *testing.T) {
	r, drv := scriptedReasoner(t)
	run := newRunView("test/m")
	run.ProtectedAliases = []string{"protected.email"}
	turns := []decideInput{
		{currentURL: "https://portal.example/", obs: observation{screenshot: browser.Screenshot{PNG: []byte("a")}}},
		{
			currentURL: "https://portal.example/next",
			obs:        observation{screenshot: browser.Screenshot{PNG: []byte("b")}, title: "Next", text: "page text"},
			history:    []stepRecord{{Kind: "click", URLBefore: "https://portal.example/"}},
			warning:    "slow page",
		},
	}
	for i, in := range turns {
		in.run, in.authority = run, cacheAuthority()
		in.run.StepsTaken = i + 3
		if _, err := r.Decide(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	assertStablePrefix(t, drv.reqs)
}
