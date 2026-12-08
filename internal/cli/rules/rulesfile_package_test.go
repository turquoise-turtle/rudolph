package rules

// `rules export` and `rules import` read and write their files with pkg/rulesfile, the package rudolph-web's download
// uses too, so the two cannot drift apart (owner approved). The goldens (export_golden_integration_test.go) check the
// bytes; this checks that there is one implementation.

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestExportAndImportUseTheRulesFilePackage(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	usesPackage := map[string]bool{}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			switch path {
			case "github.com/airbnb/rudolph/pkg/rulesfile":
				usesPackage[name] = true
			case "github.com/airbnb/rudolph/internal/csv", "encoding/csv":
				t.Errorf("%s imports %s: the rules file format belongs to pkg/rulesfile", name, path)
			}
		}
	}
	for _, name := range []string{"rules-export.go", "rules-import.go"} {
		if _, err := os.Stat(name); err != nil {
			continue
		}
		if !usesPackage[name] {
			t.Errorf("%s does not use pkg/rulesfile", name)
		}
	}
	if len(usesPackage) == 0 {
		t.Error("no file of internal/cli/rules uses pkg/rulesfile")
	}
}
