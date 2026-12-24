package localmodels

import (
	"strings"
	"testing"
)

func TestServedModelNameIsShortAndCarriesNoPath(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\someone\models\Example-35B-UD-Q4_K_M-00001-of-00002.gguf`: "Example-35B-UD-Q4_K_M",
		"/home/someone/cache/org__repo/model-Q4_K_M.gguf":                   "model-Q4_K_M",
		"/models/Upper.GGUF":        "Upper",
		"/models/a,b c.gguf":        "a-b-c",
		"/models/.gguf":             "local-model",
		"/models/\u00e9\u00e8.gguf": "local-model",
	} {
		if got := ServedModelName(in); got != want {
			t.Errorf("ServedModelName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ServedModelName("/m/" + strings.Repeat("x", 300) + ".gguf"); len(got) != maxServedNameLen {
		t.Errorf("long name kept %d bytes", len(got))
	}
}
