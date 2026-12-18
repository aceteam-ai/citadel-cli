package cmd

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

func TestBorrowServeEnabled_DefaultOff(t *testing.T) {
	t.Setenv("CITADEL_BORROW_SERVE", "")
	if on, src := borrowServeEnabled(t.TempDir()); on || src != config.BorrowServeSourceDefault {
		t.Fatalf("borrow serving must be OFF by default, got on=%v source=%q", on, src)
	}
}

func TestBorrowServeEnabled_EnvTruthyVariants(t *testing.T) {
	dir := t.TempDir()
	for _, v := range []string{"1", "true", "TRUE", "yes", "on", " on "} {
		t.Setenv("CITADEL_BORROW_SERVE", v)
		if on, src := borrowServeEnabled(dir); !on || src != config.BorrowServeSourceEnv {
			t.Fatalf("CITADEL_BORROW_SERVE=%q with no config key should enable serving (on=%v source=%q)", v, on, src)
		}
	}
}

func TestBorrowServeEnabled_EnvFalseyVariants(t *testing.T) {
	dir := t.TempDir()
	for _, v := range []string{"0", "false", "no", "off", "nonsense"} {
		t.Setenv("CITADEL_BORROW_SERVE", v)
		if on, _ := borrowServeEnabled(dir); on {
			t.Fatalf("CITADEL_BORROW_SERVE=%q should NOT enable serving", v)
		}
	}
}

// The config key wins over the deprecated env var in both directions.
func TestBorrowServeEnabled_ConfigWinsOverEnv(t *testing.T) {
	off, on := false, true
	dir := t.TempDir()
	if err := config.SaveBorrowServe(dir, &config.BorrowServe{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CITADEL_BORROW_SERVE", "1")
	if got, src := borrowServeEnabled(dir); got || src != config.BorrowServeSourceConfig {
		t.Fatalf("config enabled=false with env=1: on=%v source=%q, want off from config", got, src)
	}
	if err := config.SaveBorrowServe(dir, &config.BorrowServe{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CITADEL_BORROW_SERVE", "0")
	if got, src := borrowServeEnabled(dir); !got || src != config.BorrowServeSourceConfig {
		t.Fatalf("config enabled=true with env=0: on=%v source=%q, want on from config", got, src)
	}
}

// seamBorrowEmbeddingProbe swaps the probe seam for the duration of a test and
// restores it afterwards.
func seamBorrowEmbeddingProbe(t *testing.T, fn func() (jobs.TEIServiceInfo, bool)) {
	t.Helper()
	prev := borrowEmbeddingProbeFn
	borrowEmbeddingProbeFn = fn
	t.Cleanup(func() { borrowEmbeddingProbeFn = prev })
}

// resetBorrowEmbeddingCache clears the package-level probe cache so tests that
// exercise the real probe never inherit another test's result.
func resetBorrowEmbeddingCache(t *testing.T) {
	t.Helper()
	clear := func() {
		borrowEmbeddingMu.Lock()
		borrowEmbeddingCachedResult = borrowEmbeddingProbeResult{}
		borrowEmbeddingMu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// TestBorrowEmbeddingProviderIdentity pins aceteam-ai/citadel-cli#1270's
// serving-side wiring: the embedding provider advertises the model, dtype and
// dim it PROBED from its TEI, so a borrowing peer can confirm the vector space
// (serviceborrow.Advertisement.MatchEmbedding) before its vectors are mixed
// into an index.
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
	// Seam the probe so the test never dials a live TEI: a confirmed
	// float16/768 service.
	seamBorrowEmbeddingProbe(t, func() (jobs.TEIServiceInfo, bool) {
		return jobs.TEIServiceInfo{Model: "Alibaba-NLP/gte-multilingual-base", Dtype: "float16", Dim: 768}, true
	})

	ident := p.Identity()
	if ident.Kind != "embedding" {
		t.Fatalf("identity kind = %q, want embedding", ident.Kind)
	}
	if ident.Model != "Alibaba-NLP/gte-multilingual-base" {
		t.Fatalf("identity model = %q, want the PROBED model_id", ident.Model)
	}
	spec := p.Embedding()
	if spec == nil || spec.Dtype != "float16" || spec.Dim != 768 {
		t.Fatalf("embedding spec = %+v, want float16/768", spec)
	}
	adv := serviceborrow.Advertisement{Identity: ident, Embedding: spec, Ready: true}
	if err := adv.MatchEmbedding(ident, "float16", 768); err != nil {
		t.Fatalf("advertised identity must satisfy a float16/768 requirement: %v", err)
	}
}

// TestBorrowEmbeddingIdentityProbedNotEnv pins review feedback #3: the
// advertised model is the PROBED model_id, even when CITADEL_EMBEDDING_MODEL
// names a different model. Env is not a source of truth for what TEI serves.
func TestBorrowEmbeddingIdentityProbedNotEnv(t *testing.T) {
	resetBorrowEmbeddingCache(t)
	t.Setenv("CITADEL_EMBEDDING_MODEL", "model-from-env")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_id":"model-from-info","model_dtype":"float16"}`))
		case "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"embedding":[0,0]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CITADEL_TEI_URL", srv.URL)

	p := defaultBorrowProviders()["embedding"]
	if got := p.Identity().Model; got != "model-from-info" {
		t.Fatalf("advertised model = %q, want the probed model_id %q (env must not override the probe)", got, "model-from-info")
	}
	spec := p.Embedding()
	if spec == nil || spec.Dtype != "float16" || spec.Dim != 2 {
		t.Fatalf("advertised spec = %+v, want the probed float16/2 identity", spec)
	}
}

// TestBorrowEmbeddingSpecUnconfirmedRefused pins the fail-closed half: when the
// probe cannot confirm the local TEI identity, the provider advertises NO model
// and NO spec, and a constrained requester refuses that peer (never mixes
// vectors from an unconfirmed peer).
func TestBorrowEmbeddingSpecUnconfirmedRefused(t *testing.T) {
	t.Setenv("CITADEL_EMBEDDING_MODEL", "")
	seamBorrowEmbeddingProbe(t, func() (jobs.TEIServiceInfo, bool) {
		return jobs.TEIServiceInfo{}, false
	})

	p := defaultBorrowProviders()["embedding"]
	ident := p.Identity()
	if ident.Model != "" {
		t.Fatalf("an unconfirmed probe must advertise no model, got %q", ident.Model)
	}
	if spec := p.Embedding(); spec != nil {
		t.Fatalf("an unconfirmed probe must advertise no spec, got %+v", spec)
	}
	adv := serviceborrow.Advertisement{Identity: ident, Ready: true}
	// A model/dtype/dim-constrained requester refuses on the missing model.
	if err := adv.MatchEmbedding(serviceborrow.ServiceIdentity{Kind: "embedding", Model: "anything"}, "float16", 768); err == nil {
		t.Fatal("an unconfirmed identity must be refused by a constrained requester")
	}
	// Even without a model constraint, the missing spec refuses dtype/dim wants.
	if err := adv.MatchEmbedding(serviceborrow.ServiceIdentity{Kind: "embedding"}, "float16", 768); err == nil {
		t.Fatal("an unconfirmed identity must be refused when dtype/dim are constrained")
	}
}

// TestProbeBorrowEmbedding_CachesFailure pins review feedback #4: a FAILED probe
// is cached too, for the short negative TTL, so a down TEI does not turn every
// advertisement read into a network call.
func TestProbeBorrowEmbedding_CachesFailure(t *testing.T) {
	resetBorrowEmbeddingCache(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "tei down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CITADEL_TEI_URL", srv.URL)

	for i := 0; i < 3; i++ {
		if _, ok := probeBorrowEmbedding(); ok {
			t.Fatalf("probe %d: want ok == false for a down TEI", i)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("TEI /info hits = %d, want 1 (the failure must be cached)", got)
	}
}

// TestProbeBorrowEmbedding_RejectsUnknownDtype pins the dtype validation:
// a model_dtype outside the known alias set is never advertised as a confirmed
// identity.
func TestProbeBorrowEmbedding_RejectsUnknownDtype(t *testing.T) {
	resetBorrowEmbeddingCache(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/info" {
			http.NotFound(w, r) // no dim source either
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model_id":"some/model","model_dtype":"garbage"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CITADEL_TEI_URL", srv.URL)

	if _, ok := probeBorrowEmbedding(); ok {
		t.Fatal("an unknown model_dtype must not be advertised as confirmed")
	}
}

// TestValidEmbeddingDtype pins the admitted dtype alias set.
func TestValidEmbeddingDtype(t *testing.T) {
	for raw, want := range map[string]bool{
		"float32":  true,
		"F32":      true,
		"float16":  true,
		"bfloat16": true,
		"BF16":     true,
		"float64":  true,
		"":         false,
		"garbage":  false,
	} {
		if got := validEmbeddingDtype(raw); got != want {
			t.Errorf("validEmbeddingDtype(%q) = %v, want %v", raw, got, want)
		}
	}
}
