package execution

import (
	"encoding/json"
	"math"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// serviceConsumption uses provider acceptance evidence, not the eventual business
// outcome. Reads are operational measurements, never additional email charges.
// The caller captures this before artifact persistence can change the outcome.
func serviceConsumption(action string, result shadway.Result) *storage.UsageRecord {
	if usage := researchConsumption(action, result); usage != nil {
		return usage
	}
	if result.Indeterminate || !result.OK {
		return nil
	}
	if action == "sms.send" {
		const proofPrefix = "sms://message/"
		if !strings.HasPrefix(result.Proof, proofPrefix) || len(result.Proof) == len(proofPrefix) {
			return nil
		}
		var parts int64
		switch count := result.Output["segments"].(type) {
		case int64:
			parts = count
		case json.Number:
			var err error
			parts, err = count.Int64()
			if err != nil {
				return nil
			}
		case float64: // A durable JSON replay decodes numeric output as float64.
			if count != math.Trunc(count) || count < 1 || count > 100 {
				return nil
			}
			parts = int64(count)
		default:
			return nil
		}
		if parts < 1 || parts > 100 {
			return nil
		}
		return &storage.UsageRecord{Meter: "sms_outbound_segments", Unit: "segment", Units: parts,
			CredentialOwner: "shadway", EvidenceRef: result.Proof}
	}
	var meter, prefix string
	switch action {
	case "email.send":
		meter, prefix = "email_sent_count", "email://message/"
	case "mailbox.send", "mailbox.reply":
		meter, prefix = "email_sent_count", "mailbox://message/"
	case "mailbox.read_thread":
		meter, prefix = "inbox_read_count", "mailbox://thread/"
	case "mailbox.search":
		meter, prefix = "inbox_search_count", "mailbox://search"
	case "mailbox.get_attachment":
		meter, prefix = "inbox_attachment_count", "mailbox://message/"
	default:
		return nil
	}
	if !strings.HasPrefix(result.Proof, prefix) || (strings.HasSuffix(prefix, "/") && len(result.Proof) == len(prefix)) {
		return nil
	}
	return &storage.UsageRecord{Meter: meter, Unit: "count", Units: 1, CredentialOwner: "shadway", EvidenceRef: result.Proof}
}
