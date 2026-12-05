// Package audit names the workspace changes the audit log records and finds
// which contract operation an HTTP request is. The API middleware uses both to
// write one audit row per successful mutation without any handler taking part,
// so a new endpoint is covered as soon as it is in the contract and this table.
package audit

import "strings"

// Entry is how one contract operation appears in the audit log.
type Entry struct {
	// Action is the stable, dotted name admins filter on. It is part of the
	// public contract: never rename one, add a new name instead.
	Action string
	// TargetType names the kind of thing the operation changed.
	TargetType string
	// ResponseID is the dotted path to the target id in the JSON response body,
	// used when the path has no id parameter. Empty means "id".
	ResponseID string
}

// actions maps every mutating operationId to its audit entry. TestEveryMutationIsAudited
// fails when the contract gains a mutation that is neither here nor in skipped.
//
// Some entries name operations that are not in the contract yet
// (updateWorkspaceLimits, updateNotificationPreferences). They cost nothing
// and keep the action names stable when those endpoints land.
var actions = map[string]Entry{
	// Billing.
	"createBillingPlanChange": {Action: "billing.plan_change.created", TargetType: "billing_plan_change"},
	"createBillingTopup":      {Action: "billing.topup.created", TargetType: "billing_topup"},
	"updateWorkspaceLimits":   {Action: "workspace_limits.updated", TargetType: "workspace_limits"},

	// Models.
	"createModelConnection": {Action: "model_connection.created", TargetType: "model_connection"},
	"rotateModelConnection": {Action: "model_connection.rotated", TargetType: "model_connection"},
	"revokeModelConnection": {Action: "model_connection.revoked", TargetType: "model_connection"},
	"updateModelPolicy":     {Action: "model_policy.updated", TargetType: "model_policy"},

	// Connections to business apps.
	"createConnection": {Action: "connection.created", TargetType: "connection", ResponseID: "connection.id"},
	"deleteConnection": {Action: "connection.deleted", TargetType: "connection"},
	"requestConnector": {Action: "connector.requested", TargetType: "connector"},

	// Verified recipients.
	"challengeVerifiedRecipient": {Action: "verified_recipient.added", TargetType: "verified_recipient"},
	"verifyRecipient":            {Action: "verified_recipient.verified", TargetType: "verified_recipient"},
	"revokeVerifiedRecipient":    {Action: "verified_recipient.removed", TargetType: "verified_recipient"},
	"resolveAttentionItem":       {Action: "attention_item.resolved", TargetType: "attention_item"},

	// Organization and credentials.
	"updateOrganization":            {Action: "organization.updated", TargetType: "organization"},
	"updateNotificationPreferences": {Action: "notification_preferences.updated", TargetType: "notification_preferences"},
	"createApiKey":                  {Action: "api_key.created", TargetType: "api_key", ResponseID: "api_key.id"},
	"revokeApiKey":                  {Action: "api_key.revoked", TargetType: "api_key"},

	// Webhooks.
	"createWebhookEndpoint":       {Action: "webhook_endpoint.created", TargetType: "webhook_endpoint", ResponseID: "endpoint.id"},
	"updateWebhookEndpoint":       {Action: "webhook_endpoint.updated", TargetType: "webhook_endpoint"},
	"deleteWebhookEndpoint":       {Action: "webhook_endpoint.deleted", TargetType: "webhook_endpoint"},
	"rotateWebhookEndpointSecret": {Action: "webhook_endpoint.secret_rotated", TargetType: "webhook_endpoint"},

	// Agents, capabilities, and sources.
	"createAgent":      {Action: "agent.created", TargetType: "agent"},
	"updateAgent":      {Action: "agent.updated", TargetType: "agent"},
	"createCapability": {Action: "capability.created", TargetType: "capability"},
	"updateCapability": {Action: "capability.updated", TargetType: "capability"},

	// Actions: publish, change, restore, archive.
	"publishAction":             {Action: "action.published", TargetType: "capability", ResponseID: "capability"},
	"publishCapabilityRevision": {Action: "capability.published", TargetType: "capability"},
	"createCapabilityChange":    {Action: "capability.change_requested", TargetType: "capability"},
	"createActionMake":          {Action: "action.make_requested", TargetType: "operation"},
	"restoreCapabilityRevision": {Action: "capability.restored", TargetType: "capability_revision"},
	"archiveCapability":         {Action: "capability.archived", TargetType: "capability"},
	"updateSource":              {Action: "source.updated", TargetType: "source"},

	// Mandates and the decisions and answers that steer them.
	"createMandate":              {Action: "mandate.created", TargetType: "mandate"},
	"updateMandateConfiguration": {Action: "mandate.configured", TargetType: "mandate"},
	"createMandateAmendment":     {Action: "mandate.amended", TargetType: "mandate"},
	"pauseMandate":               {Action: "mandate.paused", TargetType: "mandate"},
	"resumeMandate":              {Action: "mandate.resumed", TargetType: "mandate"},
	"cancelMandate":              {Action: "mandate.cancelled", TargetType: "mandate"},
	"uploadMandateArtifact":      {Action: "mandate.artifact_uploaded", TargetType: "mandate"},
	"approve":                    {Action: "approval.approved", TargetType: "approval"},
	"reject":                     {Action: "approval.rejected", TargetType: "approval"},
	"approveAll":                 {Action: "approval.batch_approved", TargetType: "approval"},
	"answer":                     {Action: "approval.answered", TargetType: "approval"},
	"answerOperationNeed":        {Action: "need.answered", TargetType: "need"},
	"cancelBrowserRun":           {Action: "browser_run.cancelled", TargetType: "browser_run"},
	"createBrowserRunNote":       {Action: "browser_run.noted", TargetType: "browser_run"},
	"createCallNote":             {Action: "call.noted", TargetType: "call"},
	"startCallListen":            {Action: "call.listened", TargetType: "call"},
	"takeOverCall":               {Action: "call.taken_over", TargetType: "call"},
	"endCall":                    {Action: "call.ended", TargetType: "call"},
	"updatePhoneSettings":        {Action: "phone_settings.updated", TargetType: "phone_settings"},
	"updatePhoneResource":        {Action: "phone_resource.updated", TargetType: "phone_resource"},

	// Email: a person changing or stopping what a job sends, and how the
	// workspace's email works.
	"updateEmail":            {Action: "email.edited", TargetType: "email"},
	"stopEmail":              {Action: "email.stopped", TargetType: "email"},
	"stopEmailBatch":         {Action: "email_batch.stopped", TargetType: "email_batch"},
	"updateEmailSettings":    {Action: "email_settings.updated", TargetType: "email_settings"},
	"createEmailDomain":      {Action: "email_domain.created", TargetType: "email_sender"},
	"verifyEmailDomain":      {Action: "email_domain.checked", TargetType: "email_sender"},
	"addEmailSuppression":    {Action: "email_suppression.added", TargetType: "email_suppression", ResponseID: "address"},
	"removeEmailSuppression": {Action: "email_suppression.removed", TargetType: "email_suppression", ResponseID: "address"},
	"updateMySignature":      {Action: "person.signature_set", TargetType: "person"},

	// People. The target is the person, by sign-in user id.
	"setMyPhoto":    {Action: "person.photo_set", TargetType: "person", ResponseID: "user"},
	"deleteMyPhoto": {Action: "person.photo_removed", TargetType: "person", ResponseID: "user"},

	// Approval routing, workspace roles, and autonomy.
	"updateApprovalRouting":      {Action: "approval_routing.updated", TargetType: "approval_routing"},
	"createWorkspaceRole":        {Action: "workspace_role.created", TargetType: "workspace_role"},
	"updateWorkspaceRole":        {Action: "workspace_role.updated", TargetType: "workspace_role"},
	"deleteWorkspaceRole":        {Action: "workspace_role.deleted", TargetType: "workspace_role"},
	"addWorkspaceRoleMembers":    {Action: "workspace_role.members_added", TargetType: "workspace_role"},
	"removeWorkspaceRoleMembers": {Action: "workspace_role.members_removed", TargetType: "workspace_role"},
	"createRule":                 {Action: "rule.created", TargetType: "rule"},
	"updateRule":                 {Action: "rule.updated", TargetType: "rule"},
	"deleteRule":                 {Action: "rule.deleted", TargetType: "rule"},
	"addRuleProposal":            {Action: "rule_proposal.added", TargetType: "rule_proposal"},
	"dismissRuleProposal":        {Action: "rule_proposal.dismissed", TargetType: "rule_proposal"},
	"requestRuleProposal":        {Action: "rule_proposal.requested", TargetType: "rule_proposal"},
	"createCompanyList":          {Action: "company_list.created", TargetType: "company_list"},
	"updateCompanyList":          {Action: "company_list.updated", TargetType: "company_list"},
	"deleteCompanyList":          {Action: "company_list.deleted", TargetType: "company_list"},
	"addMandateAutonomyRule":     {Action: "mandate.autonomy_rule_added", TargetType: "mandate"},
	"createAutonomyFeedback":     {Action: "autonomy_feedback.created", TargetType: "autonomy_feedback"},

	// Resources and add-ons.
	"createPhoneResource":    {Action: "phone_number.purchased", TargetType: "phone_number"},
	"releasePhoneResource":   {Action: "phone_number.released", TargetType: "phone_number"},
	"createMailboxResource":  {Action: "mailbox.connected", TargetType: "mailbox"},
	"releaseMailboxResource": {Action: "mailbox.disconnected", TargetType: "mailbox"},
	"enableAddon":            {Action: "addon.enabled", TargetType: "addon"},
	"disableAddon":           {Action: "addon.disabled", TargetType: "addon"},
	"setSMSSendingNumber":    {Action: "addon.sms_sending_number_set", TargetType: "addon"},

	// Protected data. Only the ids are recorded, never the values.
	"captureProtectedValue": {Action: "protected_value.captured", TargetType: "protected_value"},
	"deleteProtectedValue":  {Action: "protected_value.deleted", TargetType: "protected_value"},
	"createConsentRule":     {Action: "consent_rule.created", TargetType: "consent_rule"},
	"revokeConsentRule":     {Action: "consent_rule.revoked", TargetType: "consent_rule"},
}

// skipped lists the mutating operations that change nothing in the workspace,
// with the reason. Keeping them explicit makes "not audited" a decision rather
// than an omission.
var skipped = map[string]string{
	"createBillingPaymentSession":   "opens a hosted Stripe page; the card change itself arrives by webhook",
	"createBillingDashboardSession": "opens a hosted billing portal; nothing changes until the user acts there",
	"previewRule":                   "shows how a rule reads and what it would have done; nothing is saved",
	"sendTestNotification":          "emails the caller a sample; no setting or record changes",
	"createThread":                  "records a chat message; the thread's transcript is its own record",
	"sendThreadMessage":             "records a chat message; the thread's transcript is its own record",
	"startThread":                   "the thread service records the agent and mandate it creates as agent.created and mandate.created",
	"confirmThreadCommand":          "the thread service records the command it applies as the matching mandate action",
	"testConnection":                "checks a connection; only its last-tested time changes",
}

// Lookup returns the audit entry for an operation, and false when the
// operation is not audited.
func Lookup(operationID string) (Entry, bool) {
	e, ok := actions[operationID]
	return e, ok
}

// responseIDPath splits the entry's ResponseID into JSON object keys.
func (e Entry) responseIDPath() []string {
	if e.ResponseID == "" {
		return []string{"id"}
	}
	return strings.Split(e.ResponseID, ".")
}
