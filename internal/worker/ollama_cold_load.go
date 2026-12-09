// internal/worker/ollama_cold_load.go
//
// Ollama cold-load progress signal (citadel-cli#1568).
//
// Ollama passes the readiness probe (llm_readiness.go) because its API answers,
// then blocks the first request for about 90s while it loads the model into
// VRAM. Before this file, that whole window was silent: the platform and the
// iOS client saw a healthy node and then no tokens at all, indistinguishable
// from a wedged job.
//
// The fix is a residency check before proxying: GET /api/ps lists the models
// currently loaded. When the requested model is absent, the request itself is
// doing the cold load, so the handler publishes a `loading` progress stage
// (model + ETA) immediately and repeats it every 10s while the load is in
// flight, then keeps serving. Streaming jobs therefore use progress-and-
// continue: no retry round trip and no second, duplicate load.
//
// A buffered (non-stream) job whose projected load exceeds the platform's 120s
// buffered dispatch budget is the exception. Blocking it would just turn the
// honest progress signal into a 504, so it keeps the existing model_warming
// contract and lets the platform retry. It also starts a detached, bounded
// load (single-flight per model) so the retries do not all sit in front of an
// engine that never began loading.
//
// The ETA is the last measured cold load for that model on this node, falling
// back to the backend's coarse estimate. A completed load is recorded per
// model, so a node that has already loaded a model once quotes its real time
// the next time instead of a table guess.
package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
)

const (
	// ollamaColdLoadPollEvery is how often an in-flight cold load re-checks
	// residency. It is deliberately shorter than the progress cadence: it makes
	// the measured load duration accurate to about a second, while subscribers
	// only see a progress event every ollamaColdLoadProgressEvery.
	ollamaColdLoadPollEvery = time.Second

	// ollamaColdLoadProgressEvery is the repeat cadence of the `loading`
	// progress event while a model is loading.
	ollamaColdLoadProgressEvery = 10 * time.Second

	// ollamaBufferedColdLoadBudget is the platform's buffered dispatch budget.
	// A buffered job projected to load longer than this is answered with
	// model_warming rather than blocked into a gateway timeout.
	ollamaBufferedColdLoadBudget = 120 * time.Second

	// ollamaColdLoadBackgroundTimeout bounds the detached load a buffered job
	// starts before answering model_warming. The job itself does not wait on it;
	// this only keeps a wedged engine from leaving a goroutine behind forever.
	ollamaColdLoadBackgroundTimeout = 5 * time.Minute

	// ollamaColdLoadProbeTimeout bounds one GET /api/ps so a wedged engine
	// cannot consume the job's own budget in the residency check.
	ollamaColdLoadProbeTimeout = 2 * time.Second

	// ollamaColdLoadBodyLimit bounds the /api/ps response. The list is tiny
	// (one entry per resident model); anything larger is not something this
	// probe should buffer.
	ollamaColdLoadBodyLimit = 1 << 20
)

// ollamaResidentModel is the subset of an /api/ps entry the residency check
// needs. Ollama mirrors the requested name into both fields.
type ollamaResidentModel struct {
	Name  string `json:"name"`
	Model string `json:"model"`
}

// executeOllamaWithColdLoadProgress checks whether the requested model is
// resident and, when it is not, wraps the engine request with the cold-load
// progress signal. A failed or unparseable /api/ps response falls through to
// the existing behavior: the request is simply proxied, because a residency
// check must never fail a job it cannot answer.
func (h *LLMInferenceHandler) executeOllamaWithColdLoadProgress(
	ctx context.Context,
	stream StreamWriter,
	payload *jobs.LLMInferencePayload,
) (*JobResult, error) {
	resident, err := h.ollamaModelResident(ctx, h.baseURL("ollama"), payload.Model)
	if err != nil || resident {
		return h.executeOllama(ctx, stream, payload)
	}

	eta := h.ollamaLoadEstimate(payload.Model)
	// Buffered jobs cannot ride out the platform's dispatch budget: answer with
	// the existing warming contract instead of blocking into a 504. Start the
	// load in the background first, so the retries this answer invites have a
	// real load to attach to instead of arriving at an idle engine.
	if !payload.Stream && eta > ollamaBufferedColdLoadBudget {
		h.startOllamaBackgroundLoad(payload.Model)
		return h.warming(payload.Model, int(math.Ceil(eta.Seconds())), 0, payload.Model), nil
	}

	return h.serveOllamaColdLoad(ctx, stream, payload, eta)
}

// serveOllamaColdLoad issues the engine request in the background while
// publishing a `loading` progress event immediately and then every
// ollamaColdLoadProgressEvery until /api/ps reports the model resident. The
// measured load duration is recorded once the load is known to have succeeded:
// on residency, or on a successful request result. A failed request or a
// cancelled job records nothing, so it cannot poison future ETAs.
func (h *LLMInferenceHandler) serveOllamaColdLoad(
	ctx context.Context,
	stream StreamWriter,
	payload *jobs.LLMInferencePayload,
	eta time.Duration,
) (*JobResult, error) {
	started := h.coldLoadNow()
	// Both the request goroutine (chunks) and this goroutine (progress) write to
	// the stream while a load is in flight; serialize those writes so a busy
	// cold load cannot interleave two publishes on a non-thread-safe writer.
	var writer StreamWriter = stream
	if stream != nil {
		writer = &coldLoadStreamWriter{StreamWriter: stream}
	}
	publishOllamaLoading(writer, payload.Model, int(math.Ceil(eta.Seconds())))

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type outcome struct {
		result *JobResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := h.executeOllama(reqCtx, writer, payload)
		done <- outcome{result: result, err: err}
	}()

	lastProgress := started
	recordFinished := func(out outcome) {
		if out.err != nil || out.result == nil || out.result.Status != JobStatusSuccess || ctx.Err() != nil {
			return
		}
		h.recordOllamaLoad(payload.Model, h.coldLoadNow().Sub(started))
	}

	for {
		// Prefer the request completing over waiting a full poll interval on a
		// load that has already finished.
		select {
		case out := <-done:
			recordFinished(out)
			return out.result, out.err
		default:
		}

		if !h.coldLoadWait(ctx) {
			out := <-done
			return out.result, out.err
		}

		// The load may have finished during the wait. Prefer that over issuing
		// one last progress event and a residency poll for a completed request.
		select {
		case out := <-done:
			recordFinished(out)
			return out.result, out.err
		default:
		}

		now := h.coldLoadNow()
		if models, err := h.ollamaResidentModels(ctx, h.baseURL("ollama")); err == nil {
			if ollamaResidentListContains(models, payload.Model) {
				h.recordOllamaLoad(payload.Model, now.Sub(started))
				out := <-done
				return out.result, out.err
			}
		}

		if now.Sub(lastProgress) >= h.coldLoadProgressEvery() {
			publishOllamaLoading(writer, payload.Model, remainingColdLoadETA(eta, now.Sub(started)))
			lastProgress = now
		}
	}
}

// startOllamaBackgroundLoad asks ollama to load model without generating. It is
// detached from the job on purpose: the buffered model_warming path returns
// immediately, and the platform's retry should find the load already underway.
// Single-flight per model means repeated retries while the load is in flight do
// not start another one. A completed load is recorded for future ETAs.
func (h *LLMInferenceHandler) startOllamaBackgroundLoad(model string) {
	key := ollamaModelKey(model)

	h.measuredLoadMu.Lock()
	if h.backgroundOllamaLoads == nil {
		h.backgroundOllamaLoads = map[string]struct{}{}
	}
	if _, inFlight := h.backgroundOllamaLoads[key]; inFlight {
		h.measuredLoadMu.Unlock()
		return
	}
	h.backgroundOllamaLoads[key] = struct{}{}
	h.measuredLoadMu.Unlock()

	go func() {
		started := h.coldLoadNow()
		ctx, cancel := context.WithTimeout(context.Background(), ollamaColdLoadBackgroundTimeout)
		defer cancel()

		loaded := false
		resp, err := h.postJSON(ctx, h.baseURL("ollama")+"/api/generate", map[string]any{"model": model})
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, ollamaColdLoadBodyLimit))
			resp.Body.Close()
			loaded = resp.StatusCode == http.StatusOK
		}

		h.measuredLoadMu.Lock()
		delete(h.backgroundOllamaLoads, key)
		h.measuredLoadMu.Unlock()

		if loaded {
			h.recordOllamaLoad(model, h.coldLoadNow().Sub(started))
		}
	}()
}

// ollamaModelResident reports whether GET /api/ps lists model as loaded. An
// error means residency could not be determined (the caller falls through to
// the current behavior).
func (h *LLMInferenceHandler) ollamaModelResident(ctx context.Context, baseURL, model string) (bool, error) {
	models, err := h.ollamaResidentModels(ctx, baseURL)
	if err != nil {
		return false, err
	}
	return ollamaResidentListContains(models, model), nil
}

// ollamaResidentModels returns the model names GET /api/ps reports as loaded.
// A response without a `models` key is treated as unknown rather than empty:
// anything that is not the documented response shape must not flip a job into
// the cold-load path.
func (h *LLMInferenceHandler) ollamaResidentModels(ctx context.Context, baseURL string) ([]string, error) {
	if baseURL == "" {
		return nil, fmt.Errorf("ollama base URL is not configured")
	}
	pctx, cancel := context.WithTimeout(ctx, ollamaColdLoadProbeTimeout)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/api/ps"
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama /api/ps returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, ollamaColdLoadBodyLimit))
	if err != nil {
		return nil, err
	}
	var listing struct {
		// Pointer: distinguish "no models key" (not an /api/ps response) from
		// "an empty models list" (nothing resident).
		Models *[]ollamaResidentModel `json:"models"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		return nil, err
	}
	if listing.Models == nil {
		return nil, fmt.Errorf("ollama /api/ps response has no models list")
	}
	names := make([]string, 0, len(*listing.Models))
	for _, m := range *listing.Models {
		if m.Name != "" {
			names = append(names, m.Name)
		}
		if m.Model != "" && m.Model != m.Name {
			names = append(names, m.Model)
		}
	}
	return names, nil
}

// ollamaResidentListContains reports whether any reported resident name matches
// want. Ollama accepts a model name with or without its ":latest" tag, so the
// comparison normalizes that suffix on both sides.
func ollamaResidentListContains(models []string, want string) bool {
	key := ollamaModelKey(want)
	for _, name := range models {
		if ollamaModelKey(name) == key {
			return true
		}
	}
	return false
}

// ollamaModelKey normalizes an Ollama model name for comparison and for the
// measured-load table, so "llama3" and "llama3:latest" share one entry.
func ollamaModelKey(model string) string {
	name := strings.TrimSpace(model)
	return strings.TrimSuffix(name, ":latest")
}

// ollamaLoadEstimate returns the last measured cold load for model, or the
// backend's coarse default when this node has not timed one yet.
func (h *LLMInferenceHandler) ollamaLoadEstimate(model string) time.Duration {
	h.measuredLoadMu.Lock()
	d, ok := h.measuredOllamaLoads[ollamaModelKey(model)]
	h.measuredLoadMu.Unlock()
	if ok && d > 0 {
		return d
	}
	return defaultLoadEstimate("ollama")
}

// recordOllamaLoad remembers how long a cold load actually took for future ETAs.
func (h *LLMInferenceHandler) recordOllamaLoad(model string, d time.Duration) {
	if d <= 0 {
		return
	}
	h.measuredLoadMu.Lock()
	if h.measuredOllamaLoads == nil {
		h.measuredOllamaLoads = map[string]time.Duration{}
	}
	h.measuredOllamaLoads[ollamaModelKey(model)] = d
	h.measuredLoadMu.Unlock()
}

// coldLoadNow is the injectable clock used by the cold-load loop.
func (h *LLMInferenceHandler) coldLoadNow() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// coldLoadWait blocks until the next residency poll or the context ends. The
// bool reports whether the wait completed normally (false = context ended).
// Overridable so tests can drive the loop with a fake clock.
func (h *LLMInferenceHandler) coldLoadWait(ctx context.Context) bool {
	if h.loadWait != nil {
		return h.loadWait(ctx, ollamaColdLoadPollEvery)
	}
	timer := time.NewTimer(ollamaColdLoadPollEvery)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// coldLoadProgressEvery returns the progress repeat interval, overridable in
// tests alongside the fake clock.
func (h *LLMInferenceHandler) coldLoadProgressEvery() time.Duration {
	if h.loadProgressEvery > 0 {
		return h.loadProgressEvery
	}
	return ollamaColdLoadProgressEvery
}

// remainingColdLoadETA is the still-outstanding part of eta, clamped at zero.
func remainingColdLoadETA(eta, elapsed time.Duration) int {
	remaining := eta - elapsed
	if remaining < 0 {
		remaining = 0
	}
	return int(math.Ceil(remaining.Seconds()))
}

// publishOllamaLoading emits the `loading` progress stage. Progress is
// best-effort: a dropped publish must never fail the inference job.
func publishOllamaLoading(stream StreamWriter, model string, etaSeconds int) {
	if stream == nil {
		return
	}
	_ = stream.WriteProgress(map[string]any{
		"stage":       "loading",
		"backend":     "ollama",
		"model":       model,
		"eta_seconds": etaSeconds,
	})
}

// coldLoadStreamWriter serializes the chunk/progress writes that the engine
// request goroutine and the cold-load loop issue concurrently. It preserves the
// optional reasoning channel so the ollama chat path keeps delivering reasoning
// separately from answer content.
type coldLoadStreamWriter struct {
	StreamWriter
	mu sync.Mutex
}

func (w *coldLoadStreamWriter) WriteChunk(content string, index int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.StreamWriter.WriteChunk(content, index)
}

func (w *coldLoadStreamWriter) WriteProgress(event map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.StreamWriter.WriteProgress(event)
}

func (w *coldLoadStreamWriter) WriteReasoningChunk(content string, index int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if writer, ok := w.StreamWriter.(reasoningChunkWriter); ok {
		return writer.WriteReasoningChunk(content, index)
	}
	return nil
}
