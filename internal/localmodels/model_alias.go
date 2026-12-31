package localmodels

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	modelAliasPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	ggufShardSuffix   = regexp.MustCompile(`-[0-9]{5}-of-[0-9]{5}$`)
)

// ValidModelAlias reports whether alias may be the served model id. It is a
// short, stable name with no path separators, spaces or control characters.
func ValidModelAlias(alias string) bool {
	return modelAliasPattern.MatchString(alias)
}

// ModelAliasForFile derives the served model id from a GGUF file name: the
// base name without the extension or a split-file shard suffix, so a path,
// and the user name inside it, never reaches a model list.
func ModelAliasForFile(path string) (string, error) {
	base := filepath.Base(strings.ReplaceAll(path, `\`, "/"))
	if strings.EqualFold(filepath.Ext(base), ".gguf") {
		base = base[:len(base)-len(".gguf")]
	}
	base = ggufShardSuffix.ReplaceAllString(base, "")
	if !ValidModelAlias(base) {
		return "", fmt.Errorf("cannot derive a model name from the file name; pass --alias")
	}
	return base, nil
}
