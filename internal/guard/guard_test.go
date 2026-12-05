// Package guard enforces the SDK's dependency boundary under plain `go test`.
// Application, cloud, model, and provider dependencies enter through public
// interfaces; the core may directly import only itself, the durable-execution
// substrate, and dependencies used solely to validate its public contract.
package guard

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var approvedExternalPrefixes = []string{
	"github.com/dbos-inc/dbos-transact-golang",
	"github.com/shadwayhq/shadway-runtime",
	"go.yaml.in/yaml/v3",
}

// TestSDKImportsOnlyApprovedDependencies examines normal and test imports. A
// new external dependency is an architecture decision and must be added to the
// narrow allowlist explicitly; application dependencies never belong there.
func TestSDKImportsOnlyApprovedDependencies(t *testing.T) {
	moduleRoot := sdkModuleRoot(t)
	out, err := runGoList(t, moduleRoot,
		`{{.ImportPath}}|{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}`)
	if err != nil {
		t.Fatalf("go list failed: %v", err)
	}

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		pkg, imports, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for _, imp := range strings.Fields(imports) {
			if isStandardLibrary(imp) || approvedExternal(imp) {
				continue
			}
			t.Errorf("SDK package %s imports unapproved external package %s; "+
				"keep application and vendor behavior behind an injected interface", pkg, imp)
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

func sdkModuleRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine test file path")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
}

func runGoList(t *testing.T, dir, format string) (string, error) {
	t.Helper()
	cmd := exec.Command("go", "list", "-e", "-f", format, "./...")
	cmd.Dir = dir
	out, err := cmd.Output()
	return string(out), err
}
