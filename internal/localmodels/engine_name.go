package localmodels

import (
	"path/filepath"
	"regexp"
	"strings"
)

var (
	ggufShardSuffix  = regexp.MustCompile(`-\d{5}-of-\d{5}$`)
	servedNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

const maxServedNameLen = 96

// ServedModelName is the model id every endpoint reports for a GGUF file: its
// file name without the extension and the shard suffix, so neither a path nor
// an account name can appear in it. Without an alias the engine reports the
// full path of the first shard. A comma separates aliases for the engine, so it
// is replaced like every other character outside the safe set.
func ServedModelName(model string) string {
	// Accept both separators so the result does not depend on the build OS.
	base := filepath.Base(strings.ReplaceAll(model, `\`, "/"))
	if strings.EqualFold(filepath.Ext(base), ".gguf") {
		base = base[:len(base)-len(".gguf")]
	}
	base = ggufShardSuffix.ReplaceAllString(base, "")
	base = strings.Trim(servedNameUnsafe.ReplaceAllString(base, "-"), "-.")
	if len(base) > maxServedNameLen {
		base = strings.TrimRight(base[:maxServedNameLen], "-.")
	}
	if base == "" {
		return "local-model"
	}
	return base
}
