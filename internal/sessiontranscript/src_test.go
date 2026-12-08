package sessiontranscript

import (
	"os"
	"path/filepath"
	"strings"
)

type srcFile struct{ name, src string }

// filepathGlobGo returns the non-test sources of this package.
func filepathGlobGo() ([]srcFile, error) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		return nil, err
	}
	var out []srcFile
	for _, n := range names {
		if strings.HasSuffix(n, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(n)
		if err != nil {
			return nil, err
		}
		out = append(out, srcFile{n, string(raw)})
	}
	return out, nil
}
