package composio

import "github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"

// Toolkit names re-exported from the mail vocabulary, so this package's wire
// code and the rest of the module can never disagree on them.
const (
	ToolkitGmail   = mail.ToolkitGmail
	ToolkitOutlook = mail.ToolkitOutlook
)

// defaultToolkitVersions pins each toolkit to a dated schema revision.
// Executing "latest" in production would let a vendor-side tool change
// silently alter our wire contract; a pin makes upgrades an explicit,
// reviewed bump here (or an override via Config.ToolkitVersions during a
// staged rollout). Revisit when adopting new toolkit features.
var defaultToolkitVersions = map[string]string{
	ToolkitGmail:   "20260721_00",
	ToolkitOutlook: "20260721_00",
}
