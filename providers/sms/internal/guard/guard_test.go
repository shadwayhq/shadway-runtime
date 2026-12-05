package guard

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestProviderImportsOnlySDKAndStandardLibrary(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate module")
	}
	cmd := exec.Command("go", "list", "-e", "-f", `{{.ImportPath}}|{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}`, "./...")
	cmd.Dir = filepath.Dir(filepath.Dir(filepath.Dir(file)))
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, imports, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for _, imp := range strings.Fields(imports) {
			first, _, _ := strings.Cut(imp, "/")
			if !strings.Contains(first, ".") || imp == "github.com/shadwayhq/shadway-runtime" || strings.HasPrefix(imp, "github.com/shadwayhq/shadway-runtime/") {
				continue
			}
			t.Errorf("provider package %s imports unapproved external package %s", pkg, imp)
		}
	}
}
