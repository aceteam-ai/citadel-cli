package serviceborrow

// Embedding-specific identity layer for the borrow contract
// (aceteam-ai/citadel-cli#1270). The GENERIC contract (ServiceIdentity.Match)
// covers kind/model/version; embedding additionally requires the requester to
// confirm the serving peer's dtype and dimension BEFORE mixing vectors from it
// into a local index — a vector space mismatch is silent corruption, so the
// check is fail-closed and typed.
//
// This file layers those checks ON TOP of the generic contract without changing
// it: the advertisement carries the spec in an additive optional field, and
// MatchEmbedding runs the generic Match first.

import (
	"strconv"
	"strings"
)

// EmbeddingSpec is the embedding-specific detail a serving peer advertises and
// a requester requires: the numeric dtype the embedding service runs with
// (e.g. TEI's "F32" / the operator's "float32" — compared after
// NormalizeDtype) and the embedding dimension (e.g. 768 for
// gte-multilingual-base). A zero Dim means "not advertised": a requester that
// constrains dim then refuses the peer (it cannot confirm the vector space).
type EmbeddingSpec struct {
	Dtype string `json:"dtype,omitempty"`
	Dim   int    `json:"dim,omitempty"`
}

// MatchEmbedding checks an advertisement against an embedding requirement:
// first the generic identity (kind/model/version, via Identity.Match), then the
// dtype/dimension layer (aceteam-ai/citadel-cli#1270):
//
//   - An empty wantDtype and a non-positive wantDim mean "no constraint on that
//     field" (the generic contract's rule): only the generic match stands.
//   - A constrained dtype requires the peer to advertise a spec whose
//     NormalizeDtype-equal dtype it serves. A missing spec or an empty/unlisted
//     dtype is a typed mismatch on "dtype" (fail closed — the peer cannot
//     confirm the vector space).
//   - A constrained dim (> 0) requires the peer to advertise exactly that dim.
//     An unadvertised (<= 0) or different dim is a typed mismatch on "dim".
//
// It returns nil on a match, or a *IdentityMismatchError naming the first
// differing field — the same typed refusal the generic Match returns.
func (adv Advertisement) MatchEmbedding(want ServiceIdentity, wantDtype string, wantDim int) error {
	if err := adv.Identity.Match(want); err != nil {
		return err
	}
	wantDtype = NormalizeDtype(wantDtype)
	if wantDtype == "" && wantDim <= 0 {
		return nil // nothing to confirm beyond the generic identity
	}
	if adv.Embedding == nil {
		// The peer advertises no embedding spec at all: it cannot confirm dtype
		// or dim, so any constrained want is refused (fail closed).
		if wantDtype != "" {
			return &IdentityMismatchError{Field: "dtype", Want: wantDtype, Got: ""}
		}
		return &IdentityMismatchError{Field: "dim", Want: strconv.Itoa(wantDim), Got: ""}
	}
	if wantDtype != "" {
		got := NormalizeDtype(adv.Embedding.Dtype)
		if got == "" || got != wantDtype {
			return &IdentityMismatchError{Field: "dtype", Want: wantDtype, Got: adv.Embedding.Dtype}
		}
	}
	if wantDim > 0 && adv.Embedding.Dim != wantDim {
		// Covers dim <= 0 (unadvertised) and a different advertised dim.
		return &IdentityMismatchError{Field: "dim", Want: strconv.Itoa(wantDim), Got: strconv.Itoa(adv.Embedding.Dim)}
	}
	return nil
}

// dtypeAliases folds the dtype spellings in play across TEI builds and operator
// configuration onto one canonical name, so a serving node advertising TEI's
// "F32" satisfies a requester that asks for "float32" (and vice versa) without
// either side having to know the other's spelling. Unknown spellings are
// lowercased verbatim: two unknown-but-equal spellings still match.
func NormalizeDtype(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "f32", "fp32", "float32", "float", "single":
		return "float32"
	case "f16", "fp16", "float16", "half":
		return "float16"
	case "bf16", "bfloat16":
		return "bfloat16"
	case "f64", "fp64", "float64", "double":
		return "float64"
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}
