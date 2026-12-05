package execution

import (
	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// researchConsumption recognizes provider-accepted requests, independently of
// the usefulness of returned content. Retrieval is operational and not a second
// customer charge. Provider rejection and uncertain transport are not evidence.
func researchConsumption(action string, result shadway.Result) *storage.UsageRecord {
	if result.Indeterminate {
		return nil
	}
	meter := ""
	switch action {
	case "research.search":
		if !result.OK || result.Proof != "research://search" {
			return nil
		}
		meter = "standard_search_count"
	case "research.find":
		if !result.OK || result.Proof != "research://find" {
			return nil
		}
		meter = "standard_search_count"
	case "research.deep_search":
		if !result.OK || result.Proof != "research://deep_search" {
			return nil
		}
		meter = "deep_search_count"
	case "research.read":
		if result.Proof != "research://read" {
			return nil
		}
		meter = "research_retrieval_count"
	default:
		return nil
	}
	return &storage.UsageRecord{Meter: meter, Unit: "count", Units: 1, CredentialOwner: "shadway", EvidenceRef: result.Proof}
}
