package typescript

import (
	"fmt"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// renderLock emits sdkgen.lock: the provenance record pinning a generated SDK to
// the exact generator build and contract revision that produced it. A regenerated
// SDK whose lock is unchanged proves nothing drifted. It is JSON so tooling and CI
// can diff it; JSON forbids comments, so this file carries no generated header.
func renderLock(api *ir.API, info GenInfo) string {
	version := info.GeneratorVersion
	if version == "" {
		version = "dev"
	}
	return fmt.Sprintf(`{
  "generator": "sdkgen",
  "generatorVersion": %q,
  "target": "typescript",
  "specSHA256": %q,
  "apiVersion": %q,
  "schemas": %d,
  "operations": %d
}
`, version, info.SpecSHA, api.APIVersion, len(api.Schemas), len(flattenOperations(api)))
}
