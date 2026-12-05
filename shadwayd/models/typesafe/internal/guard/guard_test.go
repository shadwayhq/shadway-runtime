// Package guard enforces the judge module's standalone dependency boundary: the
// core's Judge port (the root package only), the modeldriver error classes, and
// the standard library. Nothing of the service's internals may enter.
package guard

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// approvedExact are single packages this module may import; approvedPrefixes are
// package trees.
var (
	approvedExact    = []string{"github.com/shadwayhq/shadway-runtime"}
	approvedPrefixes = []string{
		"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver",
		// Test only: the live eval runs the shared case set through this judge.
		"github.com/shadwayhq/shadway-runtime/evals/classifier",
		"github.com/shadwayhq/shadway-runtime/classify",
		"github.com/shadwayhq/shadway-runtime/shadwayd/models/typesafe",
	}
)

func TestJudgeImportsOnlyPortsAndStandardLibrary(t *testing.T) {
	cmd := exec.Command("go", "list", "-e", "-f",
		`{{.ImportPath}}|{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}`, "./...")
	cmd.Dir = moduleRoot(t)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list failed: %v", err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, imports, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for _, imp := range strings.Fields(imports) {
			if isStandardLibrary(imp) || approved(imp) {
				continue
			}
			t.Errorf("judge package %s imports unapproved package %s", pkg, imp)
		}
	}
}

func isStandardLibrary(importPath string) bool {
	first, _, _ := strings.Cut(importPath, "/")
	return !strings.Contains(first, ".")
}

func approved(importPath string) bool {
	for _, exact := range approvedExact {
		if importPath == exact {
			return true
		}
	}
	for _, prefix := range approvedPrefixes {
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
	return filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
}
