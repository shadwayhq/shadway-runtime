package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func slack() connectors.Manifest {
	return listing("slack", "Slack", "slack.com",
		"Post messages to channels and people, and start automations from Slack messages.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "workspace", Label: "Workspace"}, {Key: "channel", Label: "Channel", Parent: "workspace"}},
		[]connectors.Object{
			object("message", "Message", "A channel or direct message: look up, post, update."),
			object("channel", "Channel", "Look up channels and their members."),
			object("user", "Person", "Look up people by email."),
		},
		"Waits on the chat-interaction design (how a person approves or answers from Slack). "+
			"Design: Slack OAuth v2 bot token with chat:write, channels:read, users:read.email; Events API for triggers "+
			"(signing secret verification, X-Slack-Signature v0 HMAC with a 5-minute timestamp window) with conversations.history as the backstop poll. "+
			"Idempotency: chat.postMessage has no key, so store-claimed plus a probe of conversations.history for our client_msg_id metadata. "+
			"Verify: conversations.history around the returned ts.")
}
