package engine

import "testing"

func TestResolveModel(t *testing.T) {
	cases := []struct {
		engine, in string
		want       string
		ok         bool
	}{
		{"granite-docling", "2b", GraniteDoclingModel2B, true},
		{"granite-docling", "500M", GraniteDoclingModel500M, true},
		{"granite-docling", GraniteDoclingModel500M, GraniteDoclingModel500M, true},
		{"granite-docling", "ibm-granite/granite-docling-v2-7b", "", false},
		{"granite-docling", "", "", false},
		// An engine with no allowlist takes the model its install carries.
		{"unlimited-ocr", "baidu/Unlimited-OCR", "", false},
		{"unlimited-ocr", "2b", "", false},
		{"no-such-engine", "2b", "", false},
	}
	for _, c := range cases {
		got, ok := ResolveModel(c.engine, c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ResolveModel(%q, %q) = %q, %v; want %q, %v", c.engine, c.in, got, ok, c.want, c.ok)
		}
	}
}

// Every alias must land on an allowed model, or ResolveModel would hand a
// caller an id the adapter then refuses.
func TestModelAliasesResolveToAllowedModels(t *testing.T) {
	for eng, aliases := range modelAliasByEngine {
		if _, restricted := modelAllowlistByEngine[eng]; !restricted {
			t.Errorf("%s has aliases but no allowlist", eng)
		}
		for alias, full := range aliases {
			if !ModelAllowed(eng, full) {
				t.Errorf("%s alias %q -> %q is not an allowed model", eng, alias, full)
			}
		}
	}
}
