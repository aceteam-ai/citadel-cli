package worker

// Token usage for every llm_inference job (aceteam-ai/aceteam#16052 C2).
//
// Every engine path returns a "usage" object in the job result, streaming or
// not, so the platform can meter a job from counts alone, without reading
// content. The shape is the OpenAI one the platform already reads
// (result.usage.prompt_tokens / completion_tokens):
//
//	{"prompt_tokens": P, "completion_tokens": C, "total_tokens": P+C,
//	 "prompt_tokens_details": {"cached_tokens": K}}
//
// prompt_tokens_details is present only when the engine reported a cached
// prompt count (vLLM with prompt token details on, llama.cpp); an engine that
// does not report one never gets a guessed 0. OpenAI-compatible streams only
// carry usage when the request asks for it, so streamed requests to those
// engines set stream_options.include_usage, the same injection the node
// gateway's metering does for its own proxied streams.

// engineUsage is an OpenAI-compatible usage object as engines report it.
type engineUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// engineTimings is llama.cpp's timings object. cache_n is the number of prompt
// tokens served from the cache; it is the cached-prompt fallback for llama.cpp
// builds whose usage object has no prompt_tokens_details.
type engineTimings struct {
	CacheN *int `json:"cache_n"`
}

// usageOutput builds the result usage object. A zero total is derived from the
// parts; cached is attached only when the engine reported it.
func usageOutput(prompt, completion, total int, cached *int) map[string]any {
	if total == 0 {
		total = prompt + completion
	}
	out := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      total,
	}
	if cached != nil && *cached >= 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": *cached}
	}
	return out
}

// output converts an engine-reported usage object (nil when the engine sent
// none) and optional llama.cpp timings into the result usage object.
func (u *engineUsage) output(t *engineTimings) map[string]any {
	var prompt, completion, total int
	var cached *int
	if u != nil {
		prompt, completion, total = u.PromptTokens, u.CompletionTokens, u.TotalTokens
		if u.PromptTokensDetails != nil {
			cached = u.PromptTokensDetails.CachedTokens
		}
	}
	if cached == nil && t != nil {
		cached = t.CacheN
	}
	return usageOutput(prompt, completion, total, cached)
}

// requestStreamUsage asks an OpenAI-compatible engine to end a streamed
// response with a usage chunk. Only set on streamed requests: vLLM rejects
// stream_options on a non-streamed one.
func requestStreamUsage(reqPayload map[string]any) {
	if stream, _ := reqPayload["stream"].(bool); stream {
		reqPayload["stream_options"] = map[string]any{"include_usage": true}
	}
}

// ensureUsage guarantees an engine-produced success result carries a usage
// object, so a path or engine that reported nothing still meters as an explicit
// zero rather than a missing field. Control results that carry no engine output
// (model_warming, model_unavailable) are left as they are.
func ensureUsage(result *JobResult) {
	if result == nil || result.Status != JobStatusSuccess || result.Output == nil {
		return
	}
	if _, control := result.Output["status"]; control {
		return
	}
	if _, ok := result.Output["usage"]; !ok {
		result.Output["usage"] = usageOutput(0, 0, 0, nil)
	}
}

// Partial usage for a generation that stopped early (aceteam-ai/aceteam#16052).
//
// A job cancelled mid-generation is billed for the work done, so its result
// carries the counts known at the stop: the platform meters and charges that
// partial usage. The same counts ride a failure when the engine breaks off
// mid-stream (recorded, not billed). Engines report usage only at the end of a
// stream, so a stopped stream has whatever the worker saw:
//
//   - completion_tokens: the generated deltas forwarded so far (content,
//     reasoning or tool-call fragments). The engines here send one token per
//     delta, so this is a count of tokens seen, not an engine-reported figure.
//     A running engine count wins when it is higher.
//   - prompt_tokens: only when the engine reported a running count mid-stream
//     (vLLM continuous usage stats, requested for vLLM streams below). Absent
//     otherwise, never a guessed 0; total_tokens is present only with it.
//
// A stream that never produced a frame, and any buffered request, has no usage.

// streamProgress records what a streamed engine response produced so far.
type streamProgress struct {
	read    bool         // the engine sent at least one frame
	deltas  int          // generated deltas forwarded to the stream
	running *engineUsage // the engine's latest running usage, if it reports one
}

func (p *streamProgress) frame() { p.read = true }
func (p *streamProgress) delta() { p.deltas++ }

// observe keeps the latest usage the engine reported on a chunk.
func (p *streamProgress) observe(u *engineUsage) {
	if u != nil {
		p.running = u
	}
}

// usage returns the usage counted up to the stop, or nil when the engine sent
// nothing. Unknown counts are omitted.
func (p *streamProgress) usage() map[string]any {
	if p == nil || !p.read {
		return nil
	}
	completion := p.deltas
	out := map[string]any{}
	if u := p.running; u != nil {
		if u.CompletionTokens > completion {
			completion = u.CompletionTokens
		}
		if u.PromptTokens > 0 {
			out["prompt_tokens"] = u.PromptTokens
			out["total_tokens"] = u.PromptTokens + completion
		}
		if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil && *u.PromptTokensDetails.CachedTokens >= 0 {
			out["prompt_tokens_details"] = map[string]any{"cached_tokens": *u.PromptTokensDetails.CachedTokens}
		}
	}
	out["completion_tokens"] = completion
	return out
}

// requestRunningUsage asks vLLM to put a running usage object on every
// streamed chunk (stream_options.continuous_usage_stats), so a stream stopped
// mid-generation still knows its prompt and completion counts. Only vLLM: other
// engines do not document the option.
func requestRunningUsage(reqPayload map[string]any, backend string) {
	if backend != "vllm" {
		return
	}
	if opts, ok := reqPayload["stream_options"].(map[string]any); ok {
		opts["continuous_usage_stats"] = true
	}
}

// partialUsage returns the usage a stopped job's result carries, or nil.
func partialUsage(result *JobResult) map[string]any {
	if result == nil || result.Output == nil {
		return nil
	}
	u, _ := result.Output["usage"].(map[string]any)
	return u
}
