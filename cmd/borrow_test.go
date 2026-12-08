package cmd

import (
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

func TestBorrowServeEnabled_DefaultOff(t *testing.T) {
	t.Setenv("CITADEL_BORROW_SERVE", "")
	if borrowServeEnabled() {
		t.Fatal("borrow serving must be OFF by default (unset env)")
	}
}

func TestBorrowServeEnabled_TruthyVariants(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "yes", "on", " on "} {
		t.Setenv("CITADEL_BORROW_SERVE", v)
		if !borrowServeEnabled() {
			t.Fatalf("CITADEL_BORROW_SERVE=%q should enable serving", v)
		}
	}
}

func TestBorrowServeEnabled_FalseyVariants(t *testing.T) {
	for _, v := range []string{"0", "false", "no", "off", "nonsense"} {
		t.Setenv("CITADEL_BORROW_SERVE", v)
		if borrowServeEnabled() {
			t.Fatalf("CITADEL_BORROW_SERVE=%q should NOT enable serving", v)
		}
	}
}

// TestBorrowEmbeddingProviderIdentity pins aceteam-ai/citadel-cli#1270's
// serving-side wiring: the embedding provider advertises the REAL model the
// node's TEI serves plus the /info-derived dtype/dim spec, so a borrowing peer
// can confirm the vector space (serviceborrow.Advertisement.MatchEmbedding)
// before its vectors are mixed into an index.
func TestBorrowEmbeddingProviderIdentity(t *testing.T) {
	t.Setenv("CITADEL_EMBEDDING_MODEL", "")
	t.Setenv("CITADEL_TEI_URL", "")
	providers := defaultBorrowProviders()
	p, ok := providers["embedding"]
	if !ok {
		t.Fatal("default providers must include embedding")
	}
	if p.Embedding == nil {
		t.Fatal("the embedding provider must advertise a dtype/dim spec hook (#1270)")
	}
	// Seam the /info probe so the test never dials a live TEI: a confirmed
	// float32/768 service.
	specFn := borrowEmbeddingSpecFn
	borrowEmbeddingSpecFn = func() *serviceborrow.EmbeddingSpec {
		return &serviceborrow.EmbeddingSpec{Dtype: "F32", Dim: 768}
	}
	t.Cleanup(func() { borrowEmbeddingSpecFn = specFn })

	ident := p.Identity()
	if ident.Kind != "embedding" {
		t.Fatalf("identity kind = %q, want embedding", ident.Kind)
	}
	if ident.Model != jobs.DefaultEmbeddingModel {
		t.Fatalf("identity model = %q, want the node's default embedding model %q", ident.Model, jobs.DefaultEmbeddingModel)
	}
	spec := p.Embedding()
	if spec == nil || spec.Dtype != "F32" || spec.Dim != 768 {
		t.Fatalf("embedding spec = %+v, want F32/768", spec)
	}
	adv := serviceborrow.Advertisement{Identity: ident, Embedding: spec, Ready: true}
	if err := adv.MatchEmbedding(serviceborrow.ServiceIdentity{Kind: "embedding", Model: jobs.DefaultEmbeddingModel}, "float32", 768); err != nil {
		t.Fatalf("advertised identity must satisfy a float32/768 requirement: %v", err)
	}
}

// TestBorrowEmbeddingSpecUnconfirmedRefused pins the fail-closed half: when the
// /info probe cannot confirm the local TEI identity, the provider advertises NO
// spec, and a dtype/dim-constrained requester refuses that peer (never mixes
// vectors from an unconfirmed peer).
func TestBorrowEmbeddingSpecUnconfirmedRefused(t *testing.T) {
	t.Setenv("CITADEL_EMBEDDING_MODEL", "")
	specFn := borrowEmbeddingSpecFn
	borrowEmbeddingSpecFn = func() *serviceborrow.EmbeddingSpec { return nil }
	t.Cleanup(func() { borrowEmbeddingSpecFn = specFn })

	adv := serviceborrow.Advertisement{
		Identity: serviceborrow.ServiceIdentity{Kind: "embedding", Model: jobs.DefaultEmbeddingModel},
		Ready:    true,
	}
	if err := adv.MatchEmbedding(serviceborrow.ServiceIdentity{Kind: "embedding", Model: jobs.DefaultEmbeddingModel}, "float32", 768); err == nil {
		t.Fatal("an unconfirmed identity must be refused by a constrained requester")
	}
}
