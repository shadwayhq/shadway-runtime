package phone_test

// The composition-root wiring recipe, kept compiling so it cannot rot. A real
// deployment differs only in the injected pieces: a Postgres-backed CallStore
// (shadwayd's phonebind), the app's ingress router behind the webhook edge, and
// real config for the Retell key and the pinned voice agent.

import (
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

func ExampleProvider() {
	// 1. Build the provider from deployment config. The Retell key doubles as the
	//    webhook-verification secret, so the ingress half comes for free.
	p, err := phone.New(phone.Config{
		APIKey:            "key_live_xxx",
		VoiceAgentID:      "agent_frontdesk",
		VoiceAgentVersion: 7, // pinned: republishing the agent cannot change live behavior
		Store:             newMemStore(),
		Clock:             memClock{now: time.Now()},
	})
	if err != nil {
		panic(err)
	}

	// 2. Bind the execute half — channel, vocabulary, reconciler, and
	//    verification policy together — in one line.
	reg := channel.NewRegistry()
	if err := provider.Bind(reg, p.Descriptor()); err != nil {
		panic(err)
	}

	// 3. The ingress half: the webhook edge hands raw deliveries to
	//    p.Descriptor().Translator and routes the resulting events. The connect
	//    helpers (ImportNumber, BindAgents, DetachAgents, RemoveNumber) drive the
	//    number pool lifecycle from shadwayd's phonebind provisioner.
	fmt.Println(p.Descriptor().Capability)
	// Output: phone
}
