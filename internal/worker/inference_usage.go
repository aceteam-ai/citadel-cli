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
