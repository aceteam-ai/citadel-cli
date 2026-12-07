package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/docparse"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

func dpPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// dpEngine is an httptest stand-in for a document_parse engine: /v1/models for
// the readiness gate and /v1/chat/completions for the adapter.
type dpEngine struct {
	*httptest.Server
	mu       sync.Mutex
	requests int
	ready    bool
	content  string
}

func newDPEngine(t *testing.T) *dpEngine {
	t.Helper()
	e := &dpEngine{ready: true, content: "# Parsed\n\nhello"}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		switch r.URL.Path {
		case "/v1/models":
			if !e.ready {
				http.Error(w, "loading", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/chat/completions":
			e.requests++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":   "served",
				"choices": []map[string]any{{"message": map[string]any{"content": e.content}, "finish_reason": "stop"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.Close)
	return e
}

type dpSwapper struct {
	mu      sync.Mutex
	calls   [][2]string
	outcome SwapOutcome
	err     error
}

func (s *dpSwapper) EnsureResident(_ context.Context, backend, model string) (SwapOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, [2]string{backend, model})
	return s.outcome, s.err
}

type dpHarness struct {
	*DocumentParseHandler
	eng      *dpEngine
	swapper  *dpSwapper
	logs     *[]string
	recorded *[]string
	built    *[][2]string // (engine, model) the adapter was built for
}

type dpOpts struct {
	installed []status.DocumentParseEngine
	def       *config.DocumentParse
	defErr    error
	local     []status.LocalEngine
	noSwapper bool
}

func newDPHarness(t *testing.T, o dpOpts) *dpHarness {
	t.Helper()
	eng := newDPEngine(t)
	sw := &dpSwapper{outcome: SwapOutcome{Ready: true}}
	var logs, recorded []string
	var built [][2]string
	cfg := DocumentParseConfig{
		Installed: func() []status.DocumentParseEngine { return o.installed },
		Default: func() (*config.DocumentParse, error) {
			if o.defErr != nil {
				return nil, o.defErr
			}
			if o.def == nil {
				return &config.DocumentParse{}, nil
			}
			cp := *o.def
			return &cp, nil
		},
		LocalEngines: func(context.Context) []status.LocalEngine { return o.local },
		Backend: func(name, model string) (docparse.Backend, error) {
			built = append(built, [2]string{name, model})
			switch name {
			case "unlimited-ocr":
				return docparse.NewUnlimitedOCR(docparse.UnlimitedOCRConfig{BaseURL: eng.URL, Model: model})
			case "granite-docling":
				return docparse.NewGraniteDocling(docparse.GraniteDoclingConfig{BaseURL: eng.URL, Model: model})
			}
			return nil, fmt.Errorf("no adapter for %s", name)
		},
		BaseURL: func(string) string { return eng.URL },
		Record:  func(name string) { recorded = append(recorded, name) },
		Log:     func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
	}
	h := NewDocumentParseHandler(cfg)
	if !o.noSwapper {
		h = h.WithSwapper(sw)
	}
	return &dpHarness{DocumentParseHandler: h, eng: eng, swapper: sw, logs: &logs, recorded: &recorded, built: &built}
}

func inst(names ...string) []status.DocumentParseEngine {
	var out []status.DocumentParseEngine
	for _, n := range names {
		e := status.DocumentParseEngine{Engine: n, Status: status.DocumentParseInstalled}
		if m, ok := status.EngineDefaultModel(n); ok {
			e.Model = m
		}
		out = append(out, e)
	}
	return out
}

func dpJob(t *testing.T, extra map[string]any) *Job {
	t.Helper()
	p := map[string]any{
		jobprivacy.BytesKey: base64.StdEncoding.EncodeToString(dpPNG(t)),
		"content_type":      "image/png",
	}
	for k, v := range extra {
		if v == nil {
			delete(p, k)
		} else {
			p[k] = v
		}
	}
	return &Job{ID: "job-1", Type: JobTypeDocumentParse, Payload: p}
}

func (h *dpHarness) run(t *testing.T, job *Job) *JobResult {
	t.Helper()
	res, err := h.Execute(context.Background(), job, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return res
}

func wantRefusal(t *testing.T, res *JobResult, reason string) {
	t.Helper()
	if res.Status != JobStatusTerminalFailure || res.Output["reason"] != reason {
		t.Fatalf("result = %+v, want a terminal refusal with reason %q", res, reason)
	}
}

// ---- registration ----

func TestDocumentParseIsAdvertisedOnlyWhileAParserIsInstalled(t *testing.T) {
	var installed []status.DocumentParseEngine
	h := NewDocumentParseHandler(DocumentParseConfig{Installed: func() []status.DocumentParseEngine { return installed }})
	r := NewRunner(nil, []JobHandler{h}, RunnerConfig{})
	has := func() bool {
		for _, jt := range r.SupportedJobTypes() {
			if jt == JobTypeDocumentParse {
				return true
			}
		}
		return false
	}
	if h.CanHandle(JobTypeDocumentParse) || has() {
		t.Fatal("advertised with no parser installed")
	}
	installed = inst("granite-docling")
	if !h.CanHandle(JobTypeDocumentParse) || !has() {
		t.Fatal("not advertised with a parser installed")
	}
	if h.CanHandle(JobTypeLLMInference) {
		t.Fatal("claims llm_inference")
	}
	installed = nil
	if has() {
		t.Fatal("still advertised after the parser was removed")
	}
}

func TestDocumentParseIsKnownGatedAndGPUBound(t *testing.T) {
	found := false
	for _, jt := range allKnownJobTypes {
		found = found || jt == JobTypeDocumentParse
	}
	if !found {
		t.Fatal("missing from allKnownJobTypes")
	}
	if gatedJobTypeReasons[JobTypeDocumentParse] == "" {
		t.Fatal("no refusal reason for a node without a parser")
	}
	if !needsGPUSlot(JobTypeDocumentParse) {
		t.Fatal("not in the GPU-bound inference lane")
	}
	if _, ok := setupPostureAllowedJobTypes[JobTypeDocumentParse]; ok {
		t.Fatal("allowed on a setup-page PC")
	}
}

// ---- selection ----

func TestDocumentParseSelectionOrder(t *testing.T) {
	both := inst("unlimited-ocr", "granite-docling")
	t.Run("request engine beats the node default", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: both, def: &config.DocumentParse{Default: "granite-docling"}})
		res := h.run(t, dpJob(t, map[string]any{"engine": "unlimited-ocr"}))
		if res.Status != JobStatusSuccess || res.Output["engine"] != "unlimited-ocr" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("node default when the request names none", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: both, def: &config.DocumentParse{Default: "granite-docling"}})
		res := h.run(t, dpJob(t, nil))
		if res.Status != JobStatusSuccess || res.Output["engine"] != "granite-docling" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("the single installed parser", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
		res := h.run(t, dpJob(t, nil))
		if res.Status != JobStatusSuccess || res.Output["engine"] != "unlimited-ocr" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("several, no default, no request is refused", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: both})
		res := h.run(t, dpJob(t, nil))
		wantRefusal(t, res, docParseReasonEngine)
		if !strings.Contains(res.Output["error"].(string), "name an engine") || len(*h.built) != 0 {
			t.Fatalf("%+v built=%v", res.Output, *h.built)
		}
	})
	t.Run("unknown or chat engine is refused", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: both})
		for _, name := range []string{"vllm", "nope"} {
			wantRefusal(t, h.run(t, dpJob(t, map[string]any{"engine": name})), docParseReasonEngine)
		}
	})
	t.Run("a request engine that is not installed goes to another node", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
		res := h.run(t, dpJob(t, map[string]any{"engine": "granite-docling"}))
		if res.Status != JobStatusRetry || res.Output["reason"] != docParseReasonNotInstalled {
			t.Fatalf("%+v", res)
		}
		var unserved *InferenceUnservedError
		if !errors.As(res.Error, &unserved) {
			t.Fatalf("error %T", res.Error)
		}
		// Aimed at this node by name, nobody else will take it, and a Nack would
		// leave the page pending for hours: a terminal refusal instead.
		res = h.run(t, dpJob(t, map[string]any{"engine": "granite-docling", "target_node": "n1"}))
		wantRefusal(t, res, docParseReasonNotInstalled)
	})
	t.Run("a stale default is refused, not replaced by the other parser", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr"), def: &config.DocumentParse{Default: "granite-docling"}})
		res := h.run(t, dpJob(t, nil))
		if res.Status != JobStatusRetry || len(*h.built) != 0 {
			t.Fatalf("%+v built=%v", res, *h.built)
		}
		// An explicit request still works.
		if res := h.run(t, dpJob(t, map[string]any{"engine": "unlimited-ocr"})); res.Status != JobStatusSuccess {
			t.Fatalf("explicit: %+v", res)
		}
	})
}

func TestDocumentParseDamagedDefaultRefusesOnlyAnUnspecificRequest(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr"), defErr: errors.New("parse document-parse.yaml: bad")})
	// Even with a single installed parser: the operator's choice is unknown.
	wantRefusal(t, h.run(t, dpJob(t, nil)), docParseReasonConfig)
	if res := h.run(t, dpJob(t, map[string]any{"engine": "unlimited-ocr"})); res.Status != JobStatusSuccess {
		t.Fatalf("explicit request blocked by a damaged default: %+v", res)
	}
}

// ---- swapping and the model ----

func TestDocumentParseAsksTheSwapManagerForTheSelectedEngineAndModel(t *testing.T) {
	h := newDPHarness(t, dpOpts{
		installed: inst("unlimited-ocr", "granite-docling"),
		def:       &config.DocumentParse{Default: "granite-docling", Model: engine.GraniteDoclingModel500M},
		local:     []status.LocalEngine{{Name: "granite-docling", Models: []string{engine.GraniteDoclingModel500M}}},
	})
	res := h.run(t, dpJob(t, nil))
	if res.Status != JobStatusSuccess {
		t.Fatalf("%+v", res)
	}
	if len(h.swapper.calls) != 1 || h.swapper.calls[0] != [2]string{"granite-docling", engine.GraniteDoclingModel500M} {
		t.Fatalf("EnsureResident calls = %v", h.swapper.calls)
	}
	if got := *h.built; len(got) != 1 || got[0] != [2]string{"granite-docling", engine.GraniteDoclingModel500M} {
		t.Fatalf("adapter built for %v", got)
	}

	// Without a node model the swap carries the model the engine is installed with.
	h = newDPHarness(t, dpOpts{installed: []status.DocumentParseEngine{{Engine: "granite-docling", Model: engine.GraniteDoclingModel500M}}})
	h.run(t, dpJob(t, nil))
	if h.swapper.calls[0][1] != engine.GraniteDoclingModel500M {
		t.Fatalf("installed model not used: %v", h.swapper.calls)
	}
}

func TestDocumentParseWarmingUsesTheExistingContract(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("granite-docling")})
	h.swapper.outcome = SwapOutcome{Ready: false, ETASeconds: 75, RetryAfterSeconds: 30, WarmingFor: engine.GraniteDoclingModel2B}
	res := h.run(t, dpJob(t, nil))
	if res.Status != JobStatusSuccess || res.Output["status"] != "model_warming" ||
		res.Output["eta_seconds"] != 75 || res.Output["retry_after"] != 30 || res.Output["warming_for"] != engine.GraniteDoclingModel2B ||
		res.Output["model"] != engine.GraniteDoclingModel2B {
		t.Fatalf("%+v", res)
	}
	if h.eng.requests != 0 || len(*h.recorded) != 0 {
		t.Fatal("a warming job reached the engine or was recorded as served")
	}
}

func TestDocumentParseSwapRefusalsKeepTheirReasons(t *testing.T) {
	cases := map[string]struct {
		err    error
		reason string
	}{
		"rate limited":    {&SwapRateLimitedError{Backend: "granite-docling", Swaps: 4, Max: 4, Window: time.Hour}, "swap_rate_limited"},
		"preflight":       {&SwapPreflightBlockedError{Backend: "granite-docling", Reason: "weights_missing"}, "weights_missing"},
		"anything else":   {errors.New("cannot swap in granite-docling: no room"), "model_unavailable"},
		"wrapped preflit": {fmt.Errorf("x: %w", &SwapPreflightBlockedError{Backend: "g", Reason: "disk_pressure"}), "disk_pressure"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newDPHarness(t, dpOpts{installed: inst("granite-docling")})
			h.swapper.err = c.err
			res := h.run(t, dpJob(t, nil))
			if res.Status != JobStatusRetry || res.Output["reason"] != c.reason {
				t.Fatalf("%+v", res)
			}
		})
	}
}

// A resident engine that serves a different size than the node asks for is
// refused; the engine is not restarted and the adapter is never built.
func TestDocumentParseRefusesAResidentEngineServingAnotherModel(t *testing.T) {
	h := newDPHarness(t, dpOpts{
		installed: inst("granite-docling"),
		def:       &config.DocumentParse{Default: "granite-docling", Model: engine.GraniteDoclingModel500M},
		local:     []status.LocalEngine{{Name: "granite-docling", Models: []string{engine.GraniteDoclingModel2B}}},
	})
	res := h.run(t, dpJob(t, nil))
	wantRefusal(t, res, docParseReasonModelMismatch)
	msg := res.Output["error"].(string)
	if !strings.Contains(msg, engine.GraniteDoclingModel2B) || !strings.Contains(msg, engine.GraniteDoclingModel500M) {
		t.Fatalf("message does not name both models: %q", msg)
	}
	if len(*h.built) != 0 || h.eng.requests != 0 || len(h.swapper.calls) != 1 {
		t.Fatalf("built=%v requests=%d swaps=%v", *h.built, h.eng.requests, h.swapper.calls)
	}
}

// An engine without a model allowlist takes the single model it reports.
func TestDocumentParseUsesTheModelAnUnrestrictedEngineReports(t *testing.T) {
	h := newDPHarness(t, dpOpts{
		installed: []status.DocumentParseEngine{{Engine: "unlimited-ocr", Model: "baidu/Unlimited-OCR"}},
		local:     []status.LocalEngine{{Name: "unlimited-ocr", Models: []string{"custom/served-ocr"}}},
	})
	if res := h.run(t, dpJob(t, nil)); res.Status != JobStatusSuccess {
		t.Fatalf("%+v", res)
	}
	if got := *h.built; len(got) != 1 || got[0][1] != "custom/served-ocr" {
		t.Fatalf("adapter built for %v", got)
	}
}

func TestDocumentParseWithoutHotswapNeedsARunningEngine(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("granite-docling"), noSwapper: true})
	res := h.run(t, dpJob(t, nil))
	if res.Status != JobStatusRetry || res.Output["reason"] != "backend_unavailable" {
		t.Fatalf("not running: %+v", res)
	}
	h = newDPHarness(t, dpOpts{installed: inst("granite-docling"), noSwapper: true,
		local: []status.LocalEngine{{Name: "granite-docling", Models: []string{engine.GraniteDoclingModel2B}}}})
	if res := h.run(t, dpJob(t, nil)); res.Status != JobStatusSuccess {
		t.Fatalf("running: %+v", res)
	}
}

// ---- readiness ----

func TestDocumentParseWaitsForTheEngineToServe(t *testing.T) {
	short := 50 * time.Millisecond
	engineReadyBudgetOverride = &short
	t.Cleanup(func() { engineReadyBudgetOverride = nil })

	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	h.eng.mu.Lock()
	h.eng.ready = false
	h.eng.mu.Unlock()
	res := h.run(t, dpJob(t, nil))
	if res.Status != JobStatusSuccess || res.Output["status"] != "model_warming" {
		t.Fatalf("loading engine: %+v", res)
	}
	if h.eng.requests != 0 {
		t.Fatal("a request was proxied into a loading engine")
	}

	// Nothing listening and no start in flight: not a warming answer.
	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	h2 := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	h2.DocumentParseHandler.cfg.BaseURL = func(string) string { return url }
	res = h2.run(t, dpJob(t, nil))
	if res.Status != JobStatusRetry || res.Output["reason"] != "engine_unavailable" {
		t.Fatalf("no listener: %+v", res)
	}
}

// ---- result ----

func TestDocumentParseReturnsTheContractResponse(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	res := h.run(t, dpJob(t, map[string]any{"page": float64(3)}))
	if res.Status != JobStatusSuccess {
		t.Fatalf("%+v", res)
	}
	for _, k := range []string{"markdown", "blocks", "page", "engine", "model", "format", "degraded"} {
		if _, ok := res.Output[k]; !ok {
			t.Errorf("output missing %q: %v", k, res.Output)
		}
	}
	page, _ := res.Output["page"].(map[string]any)
	if page["number"] != float64(3) || page["content_type"] != "image/png" || res.Output["format"] != "markdown" {
		t.Fatalf("output = %v", res.Output)
	}
	if res.Output["markdown"] != "hello" && !strings.Contains(fmt.Sprint(res.Output["markdown"]), "hello") {
		t.Fatalf("markdown = %v", res.Output["markdown"])
	}
	if got := *h.recorded; len(got) != 1 || got[0] != "unlimited-ocr" {
		t.Fatalf("recorded = %v", got)
	}
}

func TestDocumentParseRecordsOnlyServedRequests(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr", "granite-docling")})
	h.run(t, dpJob(t, nil)) // refused: several, none named
	h.run(t, dpJob(t, map[string]any{"engine": "granite-docling"}))
	if got := *h.recorded; len(got) != 1 || got[0] != "granite-docling" {
		t.Fatalf("recorded = %v", got)
	}
}

func TestDocumentParseEngineFailuresAreNotRefusals(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		http.Error(w, "boom page-content-not-echoed", http.StatusInternalServerError)
	}))
	defer bad.Close()
	h.DocumentParseHandler.cfg.BaseURL = func(string) string { return bad.URL }
	h.DocumentParseHandler.cfg.Backend = func(name, model string) (docparse.Backend, error) {
		return docparse.NewUnlimitedOCR(docparse.UnlimitedOCRConfig{BaseURL: bad.URL, Model: model})
	}
	res := h.run(t, dpJob(t, nil))
	if res.Status != JobStatusFailure || res.Output["reason"] != docParseReasonEngineFailed {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(fmt.Sprint(res.Output), "page-content-not-echoed") || strings.Contains(res.Error.Error(), "page-content-not-echoed") {
		t.Fatal("an upstream body reached the result")
	}
}

// ---- input bounds and privacy ----

func TestDocumentParseRefusesBadInputTerminally(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	tooBig := strings.Repeat("A", base64.StdEncoding.EncodedLen(docparse.MaxInputBytes)+4)
	cases := map[string]map[string]any{
		"no bytes":             {jobprivacy.BytesKey: nil},
		"not base64":           {jobprivacy.BytesKey: "!!!not-base64!!!"},
		"too large":            {jobprivacy.BytesKey: tooBig},
		"no content type":      {"content_type": nil},
		"wrong content type":   {"content_type": "image/jpeg"},
		"unsupported type":     {"content_type": "text/html"},
		"bytes are not an img": {jobprivacy.BytesKey: base64.StdEncoding.EncodeToString([]byte("hello, not an image"))},
		"page not an integer":  {"page": "three"},
		"page fractional":      {"page": 1.5},
		"max_tokens too big":   {"max_tokens": float64(docparse.MaxTokensCeiling + 1)},
		"engine not a string":  {"engine": 7},
		"engine too long":      {"engine": strings.Repeat("e", 200)},
		"content_type long":    {"content_type": strings.Repeat("x", 5000)},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			res := h.run(t, dpJob(t, extra))
			wantRefusal(t, res, docParseReasonInvalid)
			if len(*h.built) != 0 || h.eng.requests != 0 {
				t.Fatal("a refused request reached an engine")
			}
		})
	}
}

// A PDF is valid input but this engine takes images only.
func TestDocumentParsePDFToAnImageOnlyEngine(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	pdf := []byte("%PDF-1.4\n%fake\n")
	res := h.run(t, dpJob(t, map[string]any{jobprivacy.BytesKey: base64.StdEncoding.EncodeToString(pdf), "content_type": "application/pdf"}))
	wantRefusal(t, res, docParseReasonUnsupported)
}

// The page never reaches a log line, an error, or any retained rendering of the
// job.
func TestDocumentParsePageBytesAreNeverRetained(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr", "granite-docling")})
	job := dpJob(t, nil)
	b64 := job.Payload[jobprivacy.BytesKey].(string)
	probe := b64[len(b64)/2 : len(b64)/2+24]

	for name, j := range map[string]*Job{
		"ok":        dpJob(t, map[string]any{"engine": "unlimited-ocr"}),
		"ambiguous": job,
		"bad type":  dpJob(t, map[string]any{"content_type": "image/jpeg"}),
	} {
		res := h.run(t, j)
		rendered := fmt.Sprint(res.Output) + fmt.Sprint(res.Error)
		if strings.Contains(rendered, probe) {
			t.Errorf("%s: the page reached the result", name)
		}
	}
	for _, l := range *h.logs {
		if strings.Contains(l, probe) {
			t.Fatalf("the page reached a log line: %q", l)
		}
	}
	raw, _ := json.Marshal(job)
	if strings.Contains(string(raw), probe) || strings.Contains(fmt.Sprintf("%v %+v", *job, *job), probe) {
		t.Fatal("the page reached a retained rendering of the job")
	}
	if got, changed := jobprivacy.Retained(JobTypeDocumentParse, job.Payload); !changed || got[jobprivacy.BytesKey] != nil || got["content_type"] != "image/png" {
		t.Fatalf("retained payload = %v changed=%v", got, changed)
	}
}

// ---- the real default wiring ----

// With no injected edges, the handler reads the node's compose files and
// builds each engine's adapter through docparse.NodeBackend (loopback only).
func TestDocumentParseDefaultsReadTheNodeAndBuildNodeAdapters(t *testing.T) {
	h := NewDocumentParseHandler(DocumentParseConfig{ConfigDir: t.TempDir()})
	if h.CanHandle(JobTypeDocumentParse) {
		t.Fatal("advertised on an empty config dir")
	}
	for _, name := range []string{"unlimited-ocr", "granite-docling"} {
		b, err := h.cfg.Backend(name, "")
		if err != nil || b.Engine() != name {
			t.Fatalf("%s: %v %v", name, b, err)
		}
	}
}

// Every unserved path is a terminal refusal for a job aimed at this node.
func TestDocumentParseTargetedUnservedIsTerminalOnEveryPath(t *testing.T) {
	target := map[string]any{"target_node": "n1"}
	t.Run("swap error", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: inst("granite-docling")})
		h.swapper.err = &SwapRateLimitedError{Backend: "granite-docling", Swaps: 4, Max: 4, Window: time.Hour}
		wantRefusal(t, h.run(t, dpJob(t, target)), "swap_rate_limited")
	})
	t.Run("hotswap off and stopped", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: inst("granite-docling"), noSwapper: true})
		wantRefusal(t, h.run(t, dpJob(t, target)), "backend_unavailable")
	})
	t.Run("untargeted stays a retry", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: inst("granite-docling"), noSwapper: true})
		if res := h.run(t, dpJob(t, nil)); res.Status != JobStatusRetry {
			t.Fatalf("%+v", res)
		}
	})
}

// ---- an explicit request for the default engine gets the default's model ----

func TestDocumentParseExplicitRequestForTheDefaultEngineUsesTheDefaultModel(t *testing.T) {
	def := &config.DocumentParse{Default: "granite-docling", Model: engine.GraniteDoclingModel500M}
	installed := []status.DocumentParseEngine{{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}, {Engine: "unlimited-ocr", Model: "baidu/Unlimited-OCR"}}
	running500 := []status.LocalEngine{{Name: "granite-docling", Models: []string{engine.GraniteDoclingModel500M}}}

	t.Run("500M running: the request succeeds", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: installed, def: def, local: running500})
		res := h.run(t, dpJob(t, map[string]any{"engine": "granite-docling"}))
		if res.Status != JobStatusSuccess {
			t.Fatalf("%+v", res)
		}
		if got := *h.built; len(got) != 1 || got[0][1] != engine.GraniteDoclingModel500M {
			t.Fatalf("adapter built for %v", got)
		}
	})
	t.Run("stopped: the swap starts 500M, not the installed 2B", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: installed, def: def})
		h.swapper.outcome = SwapOutcome{Ready: false, ETASeconds: 60}
		h.run(t, dpJob(t, map[string]any{"engine": "granite-docling"}))
		if len(h.swapper.calls) != 1 || h.swapper.calls[0] != [2]string{"granite-docling", engine.GraniteDoclingModel500M} {
			t.Fatalf("EnsureResident calls = %v", h.swapper.calls)
		}
	})
	t.Run("naming the other engine does not use the default's model", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: installed, def: def})
		h.run(t, dpJob(t, map[string]any{"engine": "unlimited-ocr"}))
		if h.swapper.calls[0] != [2]string{"unlimited-ocr", "baidu/Unlimited-OCR"} {
			t.Fatalf("calls = %v", h.swapper.calls)
		}
	})
	t.Run("a damaged default falls back to the installed model", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: installed, defErr: errors.New("parse document-parse.yaml: bad")})
		h.run(t, dpJob(t, map[string]any{"engine": "granite-docling"}))
		if len(h.swapper.calls) != 1 || h.swapper.calls[0] != [2]string{"granite-docling", engine.GraniteDoclingModel2B} {
			t.Fatalf("EnsureResident calls = %v", h.swapper.calls)
		}
	})
}

// The refusal says what was actually asked for and by whom.
func TestDocumentParseMismatchTextNamesTheRealSource(t *testing.T) {
	running2B := []status.LocalEngine{{Name: "granite-docling", Models: []string{engine.GraniteDoclingModel2B}}}
	t.Run("from the node default", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: inst("granite-docling"), local: running2B,
			def: &config.DocumentParse{Default: "granite-docling", Model: engine.GraniteDoclingModel500M}})
		res := h.run(t, dpJob(t, map[string]any{"engine": "granite-docling"}))
		wantRefusal(t, res, docParseReasonModelMismatch)
		msg := res.Output["error"].(string)
		if !strings.Contains(msg, "default asks for "+engine.GraniteDoclingModel500M) || strings.Contains(msg, "default asks for "+engine.GraniteDoclingModel2B) {
			t.Fatalf("message = %q", msg)
		}
	})
	t.Run("from the install", func(t *testing.T) {
		h := newDPHarness(t, dpOpts{installed: []status.DocumentParseEngine{{Engine: "granite-docling", Model: engine.GraniteDoclingModel500M}}, local: running2B})
		res := h.run(t, dpJob(t, nil))
		wantRefusal(t, res, docParseReasonModelMismatch)
		msg := res.Output["error"].(string)
		if strings.Contains(msg, "default") || !strings.Contains(msg, "install") {
			t.Fatalf("message = %q", msg)
		}
	})
}

// An oversize base64 string is refused before it is decoded: it is not valid
// base64, so a decode attempt would have reported that instead.
func TestDocumentParseRefusesOversizeBase64BeforeDecoding(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	huge := strings.Repeat("!", base64.StdEncoding.EncodedLen(docparse.MaxInputBytes)+1)
	res := h.run(t, dpJob(t, map[string]any{jobprivacy.BytesKey: huge}))
	wantRefusal(t, res, docParseReasonInvalid)
	if msg := res.Output["error"].(string); !strings.Contains(msg, "too large") {
		t.Fatalf("message = %q, want the size refusal", msg)
	}
}

// content_type is echoed in refusal text, so it is capped first.
func TestDocumentParseCapsContentTypeBeforeEchoingIt(t *testing.T) {
	h := newDPHarness(t, dpOpts{installed: inst("unlimited-ocr")})
	long := strings.Repeat("x", 5000)
	res := h.run(t, dpJob(t, map[string]any{"content_type": long}))
	wantRefusal(t, res, docParseReasonInvalid)
	if strings.Contains(fmt.Sprint(res.Output)+fmt.Sprint(res.Error), long[:200]) {
		t.Fatal("the oversize content_type was echoed")
	}
}
