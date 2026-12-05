// Package guard enforces the provider module's standalone dependency boundary.
// The Retell client stays hand-written under internal packages; application code
// enters only through the SDK's public ports.
package guard

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const sdkModulePath = "github.com/shadwayhq/shadway-runtime"

// TestProviderImportsOnlySDKAndStandardLibrary examines normal and test imports.
// A provider depending on an application or vendor SDK fails in ordinary CI.
func TestProviderImportsOnlySDKAndStandardLibrary(t *testing.T) {
	moduleRoot := providerModuleRoot(t)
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
			if isStandardLibrary(imp) || imp == sdkModulePath || strings.HasPrefix(imp, sdkModulePath+"/") {
				continue
			}
			t.Errorf("provider package %s imports unapproved external package %s; "+
				"providers may import only the Shadway SDK and standard library", pkg, imp)
		}
	}
}

func isStandardLibrary(importPath string) bool {
	first, _, _ := strings.Cut(importPath, "/")
	return !strings.Contains(first, ".")
}

func providerModuleRoot(t *testing.T) string {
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
