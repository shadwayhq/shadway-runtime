package browser_test

import (
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
)

type exampleClock struct{}

func (exampleClock) Now() time.Time { return time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC) }

// ExampleProvider is the composition-root recipe: build the provider over the
// app's run store, bind its Descriptor, and hand the Sessions surface to the
// runtime's run loop.
func ExampleProvider() {
	store := newMemStore() // the app's durable RunStore adapter

	p, err := browser.New(browser.Config{
		APIKey:     "steel-key-from-config",
		MaxSteps:   40,
		MaxMinutes: 15,
		Store:      store,
		Clock:      exampleClock{},
	})
	if err != nil {
		fmt.Println("assemble:", err)
		return
	}

	registry := channel.NewRegistry()
	if err := provider.Bind(registry, p.Descriptor()); err != nil {
		fmt.Println("bind:", err)
		return
	}

	// The runtime's browser runner drives p.Sessions(); the model never does.
	_ = p.Sessions()

	var _ shadway.Channel // the channel is reached only through the proxy
	fmt.Println("bound capability:", p.Descriptor().Capability)
	// Output: bound capability: browser
}
