// internal/worker/inference_liveness.go
//
// Liveness progress while an inference request is in flight (citadel-cli#1571).
//
// Between the `start` event and the first `chunk`, an llm_inference job used to
// be silent: on a slow (often CPU-bound) node a long prompt can take minutes of
// prefill before the first token, and the platform could not tell that node
// from a dead one. While the engine request runs, the handler now publishes a
// `progress` event every inferenceLivenessEvery carrying only the elapsed
// seconds and, when the node can tell, the phase. It never carries payload
// content or prompt text.
//
// The phase is what the node actually observes: `loading_model` once the
// Ollama cold-load path reports a load, `prefill` on a streaming request that
// has produced no token yet, and `generating` once a token (answer or
// reasoning) has been written. A buffered request with no load signal reports
// no phase, because the node cannot see inside it.
//
// The ticker stops before Execute returns, so no tick can follow the job's
// terminal event, and it stops at once when the job context ends (cancel,
// deadline or shutdown).
package worker

import (
	"context"
	"math"
	"sync"
	"time"
)

// inferenceLivenessEvery is the cadence of the liveness progress event.
const inferenceLivenessEvery = 15 * time.Second

// Phases a liveness event may carry.
const (
	livenessPhaseLoadingModel = "loading_model"
	livenessPhasePrefill      = "prefill"
	livenessPhaseGenerating   = "generating"
)

// livenessStream wraps the job's stream while the engine request runs. It
// serializes the ticker's progress writes with the engine path's chunk writes
// and watches those writes to know the phase.
type livenessStream struct {
	StreamWriter
	mu    sync.Mutex
	phase string
}

func (w *livenessStream) WriteChunk(content string, index int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.phase = livenessPhaseGenerating
	return w.StreamWriter.WriteChunk(content, index)
}

func (w *livenessStream) WriteReasoningChunk(content string, index int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	writer, ok := w.StreamWriter.(reasoningChunkWriter)
	if !ok {
		return nil
	}
	w.phase = livenessPhaseGenerating
	return writer.WriteReasoningChunk(content, index)
}

// WriteProgress forwards the engine path's own progress (the Ollama cold-load
// `loading` stage) and takes the loading_model phase from it until a token
// arrives.
func (w *livenessStream) WriteProgress(event map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if stage, _ := event["stage"].(string); stage == "loading" && w.phase != livenessPhaseGenerating {
		w.phase = livenessPhaseLoadingModel
	}
	return w.StreamWriter.WriteProgress(event)
}

// tick publishes one liveness event. Progress is best-effort: a dropped
// publish never fails the job.
func (w *livenessStream) tick(elapsed time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	event := map[string]any{
		"elapsed_seconds": int(math.Round(elapsed.Seconds())),
	}
	if w.phase != "" {
		event["phase"] = w.phase
	}
	_ = w.StreamWriter.WriteProgress(event)
}

// startInferenceLiveness wraps stream and starts the liveness ticker. The
// returned stop func halts the ticker and waits for it, so no tick is
// published after it returns. A nil stream gets no ticker.
func (h *LLMInferenceHandler) startInferenceLiveness(ctx context.Context, stream StreamWriter, streaming bool) (StreamWriter, func()) {
	if stream == nil {
		return stream, func() {}
	}
	live := &livenessStream{StreamWriter: stream}
	if streaming {
		live.phase = livenessPhasePrefill
	}
	every := h.livenessEvery
	if every <= 0 {
		every = inferenceLivenessEvery
	}
	started := time.Now()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				// A stop or cancel that raced the tick wins.
				select {
				case <-stop:
					return
				case <-ctx.Done():
					return
				default:
				}
				live.tick(time.Since(started))
			}
		}
	}()
	var once sync.Once
	return live, func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}
