// Package guard enforces shadwayd's dependency boundary under plain `go test`.
//
// shadwayd is a service, not the SDK, so its allowlist is wider than the core's:
// it may take the infrastructure a hosted API needs — the durable-execution
// substrate, the Postgres driver, the generated-server runtime, and the
// contract-conformance tooling used only in tests. The boundary it protects is
// narrower but just as important: NO vendor model or provider SDK may enter the
// service. Those live in their own nested modules (shadwayd/models/*, the
// runtime's providers/*) and are reached only through the runtime's injected
// interfaces, selected at the composition root. A model swap must never be a
// core-package edit.
package guard

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var approvedExternalPrefixes = []string{
	// The runtime this service is a composition root over.
	"github.com/shadwayhq/shadway-runtime",
	// The durable-execution substrate (also arrives transitively via the runtime).
	"github.com/dbos-inc/dbos-transact-golang",
	// The Postgres driver: shadwayd owns real multi-tenant persistence.
	"github.com/jackc/pgx",
	"github.com/jackc/puddle",
	"github.com/jackc/pgpassfile",
	"github.com/jackc/pgservicefile",
	"github.com/jackc/pgerrcode",
	// The runtime for oapi-codegen-generated server/handler code.
	"github.com/oapi-codegen/runtime",
	// Text extraction for the artifact store. Both are parsers with no vendor
	// service behind them: dslipak/pdf reads PDF text layers (stdlib-only
	// fork of rsc.io/pdf), and x/net/html is the Go project's HTML tokenizer.
	// They live in the service because ingestion is a runtime step, not a
	// provider action.
	"github.com/dslipak/pdf",
	// Local numbering metadata validates US destinations; no provider/network client.
	"github.com/nyaruka/phonenumbers/v2",
	"golang.org/x/net/html",
	// Contract-conformance tooling — TEST ONLY. The service validates its own
	// responses against openapi.yaml in test builds; these never ship in the
	// serving binary (guarded by staying in _test.go files).
	"github.com/pb33f/libopenapi",
	"github.com/pb33f/libopenapi-validator",
	"go.yaml.in/yaml",
}

// TestServiceImportsOnlyApprovedDependencies examines normal and test imports.
// A new external dependency is an architecture decision and must be added to
// the allowlist explicitly, with a note on why the service (not a provider or
// model module) is the right place for it. Vendor model/provider SDKs never
// belong here.
func TestServiceImportsOnlyApprovedDependencies(t *testing.T) {
	moduleRoot := moduleRoot(t)
	out, err := runGoList(t, moduleRoot,
		`{{.ImportPath}}|{{join .Imports " "}}|{{join .TestImports " "}} {{join .XTestImports " "}}`)
	if err != nil {
		t.Fatalf("go list failed: %v", err)
	}

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			continue
		}
		pkg := parts[0]
		for _, imp := range strings.Fields(parts[1]) {
			if isStandardLibrary(imp) || approvedExternal(imp) {
				continue
			}
			t.Errorf("shadwayd package %s imports unapproved external package %s; "+
				"keep vendor model/provider behavior in a nested module behind an injected interface", pkg, imp)
		}
		for _, imp := range strings.Fields(parts[2]) {
			// The Go style skill requires joined-worker leak tests. goleak is
			// test infrastructure, never an allowed serving-binary dependency.
			if isStandardLibrary(imp) || approvedExternal(imp) || imp == "go.uber.org/goleak" {
				continue
			}
			t.Errorf("shadwayd package %s imports unapproved test package %s", pkg, imp)
		}
	}
}

func isStandardLibrary(importPath string) bool {
	first, _, _ := strings.Cut(importPath, "/")
	return !strings.Contains(first, ".")
}

func approvedExternal(importPath string) bool {
	for _, prefix := range approvedExternalPrefixes {
		if importPath == prefix || strings.HasPrefix(importPath, prefix+"/") {
			return true
		}
	}
	return false
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine test file path")
	}
	// .../shadwayd/internal/guard/guard_test.go → .../shadwayd
	return filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
}

func runGoList(t *testing.T, dir, format string) (string, error) {
	t.Helper()
	cmd := exec.Command("go", "list", "-e", "-f", format, "./...")
	cmd.Dir = dir
	out, err := cmd.Output()
	return string(out), err
}
