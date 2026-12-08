package acpsession

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The adapter opens no listener and makes no network call: neither package may
// import net or net/http. (A pipe pair from os/io is the whole transport.)
func TestPackagesImportNoNetworking(t *testing.T) {
	for _, dir := range []string{".", "../acpclient"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources in %s", dir)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range af.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				if p == "net" || strings.HasPrefix(p, "net/") {
					t.Errorf("%s imports %s", f, p)
				}
			}
		}
	}
}
