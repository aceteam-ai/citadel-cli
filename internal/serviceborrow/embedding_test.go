package serviceborrow

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestEmbeddingMatch_GenericMismatchFirst pins the ordering: the GENERIC
// identity check runs before the embedding dtype/dim checks, so a wrong-kind or
// wrong-model peer is refused with the generic reason even when its dtype/dim
// would have matched (aceteam-ai/citadel-cli#1270).
func TestEmbeddingMatch_GenericMismatchFirst(t *testing.T) {
	adv := Advertisement{
		Identity:  ServiceIdentity{Kind: "embedding", Model: "other-model"},
		Embedding: &EmbeddingSpec{Dtype: "float32", Dim: 768},
		Ready:     true,
	}
	err := adv.MatchEmbedding(ServiceIdentity{Kind: "embedding", Model: "gte-multilingual-base"}, "float32", 768)
	var mm *IdentityMismatchError
	if !errors.As(err, &mm) || mm.Field != "model" {
		t.Fatalf("want a model mismatch, got %v", err)
	}
}

func TestEmbeddingMatch(t *testing.T) {
	adv := Advertisement{
		Identity:  ServiceIdentity{Kind: "embedding", Model: "gte-multilingual-base"},
		Embedding: &EmbeddingSpec{Dtype: "F32", Dim: 768},
		Ready:     true,
	}
	want := ServiceIdentity{Kind: "embedding", Model: "gte-multilingual-base"}

	tests := []struct {
		name      string
		wantDtype string
		wantDim   int
		wantErr   bool
		field     string
	}{
		{name: "exact match after dtype normalization", wantDtype: "float32", wantDim: 768},
		{name: "dtype alias float32 vs F32", wantDtype: "float32", wantDim: 0},
		{name: "no constraints", wantDtype: "", wantDim: 0},
		{name: "dtype mismatch", wantDtype: "float16", wantDim: 0, wantErr: true, field: "dtype"},
		{name: "dim mismatch", wantDtype: "", wantDim: 384, wantErr: true, field: "dim"},
		{name: "dim and dtype mismatch reports dtype first", wantDtype: "float16", wantDim: 384, wantErr: true, field: "dtype"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := adv.MatchEmbedding(want, tc.wantDtype, tc.wantDim)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("MatchEmbedding(%q, %d) = %v, want nil", tc.wantDtype, tc.wantDim, err)
				}
				return
			}
			var mm *IdentityMismatchError
			if !errors.As(err, &mm) {
				t.Fatalf("want *IdentityMismatchError, got %v", err)
			}
			if mm.Field != tc.field {
				t.Fatalf("mismatch field = %q, want %q", mm.Field, tc.field)
			}
		})
	}
}

// TestEmbeddingMatch_UnconfirmedRefused pins the fail-closed rule: a peer that
// cannot CONFIRM the dtype/dim it serves (no spec, or dim unadvertised) is
// refused whenever the requester constrains that field — a requester must never
// mix vectors from an unconfirmed peer (aceteam-ai/citadel-cli#1270).
func TestEmbeddingMatch_UnconfirmedRefused(t *testing.T) {
	want := ServiceIdentity{Kind: "embedding", Model: "gte-multilingual-base"}

	noSpec := Advertisement{Identity: want, Ready: true}
	if err := noSpec.MatchEmbedding(want, "float32", 768); err == nil {
		t.Fatal("peer with no embedding spec must be refused when dtype is constrained")
	}
	if err := noSpec.MatchEmbedding(want, "", 768); err == nil {
		t.Fatal("peer with no embedding spec must be refused when dim is constrained")
	}
	// Unconstrained: nothing to confirm, the generic match stands.
	if err := noSpec.MatchEmbedding(want, "", 0); err != nil {
		t.Fatalf("unconstrained want must fall through to the generic match: %v", err)
	}

	noDim := Advertisement{Identity: want, Embedding: &EmbeddingSpec{Dtype: "float32"}, Ready: true}
	if err := noDim.MatchEmbedding(want, "", 768); err == nil {
		t.Fatal("peer with unadvertised dim must be refused when dim is constrained")
	}
	if err := noDim.MatchEmbedding(want, "float32", 0); err != nil {
		t.Fatalf("dtype-only want against a dtype-confirmed peer must pass: %v", err)
	}
}

// TestNormalizeDtype pins the TEI dtype alias folding: both sides normalize
// before comparing, so a serving node advertising TEI's "F32" satisfies a
// requester that asks for "float32" (the glue run in the issue used
// --dtype float32 while the TEI image reports F32).
func TestNormalizeDtype(t *testing.T) {
	for raw, want := range map[string]string{
		"F32":      "float32",
		"float32":  "float32",
		"FP32":     "float32",
		"Float":    "float32",
		"F16":      "float16",
		"float16":  "float16",
		"half":     "float16",
		"BF16":     "bfloat16",
		"bfloat16": "bfloat16",
		"F64":      "float64",
		"":         "",
		"  F32 ":   "float32",
		"weird":    "weird",
	} {
		if got := NormalizeDtype(raw); got != want {
			t.Errorf("NormalizeDtype(%q) = %q, want %q", raw, got, want)
		}
	}
}

// TestEmbeddingAdvertisementJSONRoundTrip pins the wire contract: the embedding
// spec rides the advertisement additively (`embedding` omitted for non-embedding
// services), so a pre-#1270 peer's advertisement still decodes.
func TestEmbeddingAdvertisementJSONRoundTrip(t *testing.T) {
	adv := Advertisement{
		Identity:  ServiceIdentity{Kind: "embedding", Model: "gte-multilingual-base"},
		Capacity:  Capacity{Device: "cuda"},
		Embedding: &EmbeddingSpec{Dtype: "F32", Dim: 768},
		Ready:     true,
	}
	body, err := json.Marshal(adv)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Advertisement
	if err := json.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Embedding == nil || back.Embedding.Dtype != "F32" || back.Embedding.Dim != 768 {
		t.Fatalf("round-tripped embedding spec = %+v", back.Embedding)
	}

	var legacy map[string]any
	if err := json.Unmarshal([]byte(`{"identity":{"kind":"transcription"},"ready":true}`), &legacy); err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	if _, present := legacy["embedding"]; present {
		t.Fatal("a non-embedding advertisement must omit the embedding field")
	}
	plain, err := json.Marshal(Advertisement{Identity: ServiceIdentity{Kind: "transcription"}, Ready: true})
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if !json.Valid(plain) {
		t.Fatal("legacy advertisement must remain valid JSON")
	}
	var legacyBack Advertisement
	if err := json.Unmarshal(plain, &legacyBack); err != nil {
		t.Fatalf("legacy unmarshal: %v", err)
	}
	if legacyBack.Embedding != nil {
		t.Fatal("legacy advertisement must decode with a nil embedding spec")
	}
}
