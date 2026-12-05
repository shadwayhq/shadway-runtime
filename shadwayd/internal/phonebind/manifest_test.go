package phonebind

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

// offeredSpecs is the activated-vocabulary fixture the manifest is compiled from:
// two capabilities plus the phone actions, so the recursion exclusion and the
// namespace scope both have something to bite on.
func offeredSpecs() []shadway.ActionSpec {
	return []shadway.ActionSpec{
		{Name: "email.send", Params: []shadway.ParamSpec{
			{Key: "to", Required: true}, {Key: "subject", Required: true},
			{Key: "body", Required: true}, {Key: "cc"},
		}},
		{Name: "sms.send", Params: []shadway.ParamSpec{
			{Key: "to", Required: true}, {Key: "text", Required: true},
		}},
		{Name: phone.ActionCall, Params: []shadway.ParamSpec{{Key: "phone_number", Required: true}}},
		{Name: phone.ActionGetCall, Params: []shadway.ParamSpec{{Key: "call_id", Required: true}}},
	}
}

func TestToolManifestOffer(t *testing.T) {
	m := newToolManifest(offeredSpecs())
	cases := []struct {
		name         string
		namespaces   []string
		prohibitions []string
		want         []string
	}{
		{
			name:       "scoped to granted namespaces, phone.call excluded",
			namespaces: []string{"email", "phone"},
			want:       []string{"email.send", phone.ActionGetCall},
		},
		{
			name:         "prohibition drops a granted action",
			namespaces:   []string{"email", "phone"},
			prohibitions: []string{"email.send"},
			want:         []string{phone.ActionGetCall},
		},
		{
			name:       "an ungranted namespace offers nothing from it",
			namespaces: []string{"sms"},
			want:       []string{"sms.send"},
		},
		{
			name:       "no delegation scope offers nothing at all",
			namespaces: nil,
			want:       nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := m.offer(tc.namespaces, tc.prohibitions)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("offer(%v, %v) = %v, want %v", tc.namespaces, tc.prohibitions, got, tc.want)
			}
		})
	}
}

// TestToolManifestFilterNarrowsMidCall is the mid-call narrowing case: an authority
// amendment that adds a prohibition drops the newly-forbidden tool from the offer,
// re-filtering the claim-time ceiling without needing the namespace scope again.
func TestToolManifestFilterNarrowsMidCall(t *testing.T) {
	m := newToolManifest(offeredSpecs())
	claimTime := m.offer([]string{"email", "phone"}, nil)

	narrowed := m.filter(claimTime, []string{"email.send"})
	if want := []string{phone.ActionGetCall}; !reflect.DeepEqual(narrowed, want) {
		t.Fatalf("filter after new prohibition = %v, want %v", narrowed, want)
	}

	// A refresh over a call that advertised no ceiling advertises none again.
	if got := m.filter(nil, []string{"email.send"}); got != nil {
		t.Fatalf("filter over an empty ceiling = %v, want nil", got)
	}
}

func TestToolManifestRenderCompactSchema(t *testing.T) {
	m := newToolManifest(offeredSpecs())
	got := m.render([]string{"email.send", phone.ActionGetCall})
	want := "email.send(to, subject, body, cc?)\nphone.get_call(call_id)"
	if got != want {
		t.Fatalf("render =\n%q\nwant\n%q", got, want)
	}
	if got := m.render(nil); got != "" {
		t.Fatalf("render(nil) = %q, want empty", got)
	}
}

// TestToolManifestExcludesSelfPlacement proves phone.call is never in the offered
// universe, so no grant can advertise it.
func TestToolManifestExcludesSelfPlacement(t *testing.T) {
	m := newToolManifest(offeredSpecs())
	got := m.offer([]string{"phone"}, nil)
	if want := []string{phone.ActionGetCall}; !reflect.DeepEqual(got, want) {
		t.Fatalf("phone-scoped offer = %v, want only %v", got, want)
	}
}

func TestClaimBoundsCarriesToolsAndCommit(t *testing.T) {
	cases := []struct {
		name      string
		tools     []string
		wantTools []string
		wantKey   bool
	}{
		{name: "nil tools omits the ceiling", tools: nil, wantTools: nil, wantKey: false},
		{name: "explicit empty ceiling denies all", tools: []string{}, wantTools: []string{}, wantKey: true},
		{name: "named tools stamp the ceiling", tools: []string{"email.send"}, wantTools: []string{"email.send"}, wantKey: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := claimBounds(tc.tools)
			var env struct {
				Commit *struct {
					MayCommit bool `json:"may_commit"`
				} `json:"commit"`
				Tools *[]string `json:"tools"`
			}
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("claimBounds is not valid JSON: %v", err)
			}
			if env.Commit == nil || !env.Commit.MayCommit {
				t.Fatalf("claimBounds dropped the commit authority: %s", raw)
			}
			if (env.Tools != nil) != tc.wantKey {
				t.Fatalf("tools key present = %v, want %v (%s)", env.Tools != nil, tc.wantKey, raw)
			}
			if got := boundsTools(raw); !reflect.DeepEqual(got, tc.wantTools) {
				t.Fatalf("boundsTools = %v, want %v", got, tc.wantTools)
			}
		})
	}
}
