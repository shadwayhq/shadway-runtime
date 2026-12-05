// Package guard enforces the model driver module's standalone dependency
// boundary. A model driver depends on exactly two things: the modeldriver port it
// implements and, if it needs one, its vendor's SDK. This driver needs no vendor
// SDK — it speaks the OpenAI-compatible endpoint through the port's shared wire
// package and the standard library — so the boundary here is the port and stdlib
// alone. Nothing of the service's internals ever may be imported.
package guard

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// approvedExternalPrefixes is the closed set of non-stdlib imports this module may
// take: the port package and its subpackages, and the module's own packages.
var approvedExternalPrefixes = []string{
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver",
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope",
}

func TestDriverImportsOnlyPortAndStandardLibrary(t *testing.T) {
	moduleRoot := moduleRoot(t)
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
			if isStandardLibrary(imp) || approved(imp) {
				continue
			}
			t.Errorf("model driver package %s imports unapproved external package %s; "+
				"a driver may import only the modeldriver port, its vendor SDK, and the standard library", pkg, imp)
		}
	}
}

func isStandardLibrary(importPath string) bool {
	first, _, _ := strings.Cut(importPath, "/")
	return !strings.Contains(first, ".")
}

func approved(importPath string) bool {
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
	// .../models/dashscope/internal/guard/guard_test.go → .../models/dashscope
	return filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
}

func runGoList(t *testing.T, dir, format string) (string, error) {
	t.Helper()
	cmd := exec.Command("go", "list", "-e", "-f", format, "./...")
	cmd.Dir = dir
	out, err := cmd.Output()
	return string(out), err
}
