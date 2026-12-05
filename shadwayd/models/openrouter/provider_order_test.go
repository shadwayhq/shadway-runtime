package openrouter

import (
	"reflect"
	"testing"
)

func TestParseProviderOrder(t *testing.T) {
	got, err := ParseProviderOrder(" deepseek/deepseek-v4.1-flash=deepseek, novita ;; ")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"deepseek/deepseek-v4.1-flash": {"deepseek", "novita"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseProviderOrder = %v, want %v", got, want)
	}
	if _, err := ParseProviderOrder("no-equals"); err == nil {
		t.Fatal("want error for an entry without '='")
	}
}

func TestPreferencesPinOnlyListedModels(t *testing.T) {
	d := &Driver{providers: map[string][]string{"deepseek/deepseek-v4.1-flash": {"deepseek"}}}
	pinned := d.preferences("deepseek/deepseek-v4.1-flash")
	if !reflect.DeepEqual(pinned.Order, []string{"deepseek"}) || pinned.AllowFallbacks == nil || *pinned.AllowFallbacks {
		t.Fatalf("pinned preferences = %+v", pinned)
	}
	if other := d.preferences("anthropic/claude-sonnet-4.6"); other.Order != nil || other.AllowFallbacks != nil {
		t.Fatalf("unpinned model got %+v", other)
	}
}
