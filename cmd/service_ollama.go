// cmd/service_ollama.go
//
// cmd-side glue for the aceteam-ai/citadel-cli#1209 ollama residency policy
// (OLLAMA_MAX_LOADED_MODELS). The pure resolution lives in
// services/ollama_policy.go; this file turns the manifest
// `ollama_max_loaded_models:` field into the env entry the compose key-only
// `environment: [OLLAMA_MAX_LOADED_MODELS]` passthrough consumes, mirroring
// cmd/service_bind.go's role for the #1023 bind hatch.
package cmd

import (
	"context"
	"fmt"

	svcports "github.com/aceteam-ai/citadel-cli/services"
)

// composeEnvForStrictServiceStart constructs startService's complete compose
// process environment before any runtime selection, inspection, adoption, or
// stale-container removal can occur. A negative manifest policy returns an
// error here so startService remains side-effect-free on invalid input.
func composeEnvForStrictServiceStart(serviceName string, service Service, bindEnv map[string]string, storeCfg svcports.ModelStoreConfig) ([]string, error) {
	// Validate against an empty slice first: composeEnv resolves/creates the
	// workspace, so it must not run for a policy that will be refused.
	if _, err := svcports.OllamaMaxLoadedModelsComposeEnv(nil, serviceName, service.OllamaMaxLoadedModels); err != nil {
		return nil, err
	}
	if _, err := svcports.OllamaKeepAliveComposeEnv(nil, serviceName, service.OllamaKeepAlive); err != nil {
		return nil, err
	}
	// aceteam-ai/citadel-cli#2200: a refused extra_args flag fails the start
	// naming the flag, before anything touches the container runtime.
	if _, err := svcports.ValidateExtraArgs(serviceName, service.ExtraArgs); err != nil {
		return nil, err
	}
	// aceteam-ai/citadel-cli#2171: likewise a refused memory_limit.
	if _, err := svcports.ParseMemoryLimit(serviceName, service.MemoryLimit); err != nil {
		return nil, err
	}
	// aceteam-ai/citadel-cli#2203: likewise refuse a model_store the resolver
	// rejects before composeEnv creates anything.
	if _, err := modelStoreEnvFor(nil, serviceName, storeCfg); err != nil {
		return nil, err
	}
	// aceteam-ai/citadel-cli#2067: an unresolved workspace must fail the start
	// loudly -- injecting nothing would let a workspace-binding compose (the
	// meeting stack's :- default) bind the home default of whoever runs compose.
	if err := requireWorkspaceForComposeUp(); err != nil {
		return nil, fmt.Errorf("cannot start %s: %w", serviceName, err)
	}
	env := append(composeEnv(), bindEnvEntries(bindEnv)...)
	env, err := svcports.OllamaMaxLoadedModelsComposeEnv(env, serviceName, service.OllamaMaxLoadedModels)
	if err != nil {
		return nil, err
	}
	env, err = svcports.OllamaKeepAliveComposeEnv(env, serviceName, service.OllamaKeepAlive)
	if err != nil {
		return nil, err
	}
	// aceteam-ai/citadel-cli#1269: GPU-aware tei image tag / CPU thread opt-in
	// (tei only; nil for every other service).
	env = append(env, teiComposeEnvEntries(serviceName, service.Threads)...)
	// aceteam-ai/citadel-cli#2171: the manifest memory cap (explicit empty
	// entry otherwise, so an ambient value cannot cap or uncap the engine).
	env, err = svcports.MemoryLimitComposeEnv(env, serviceName, service.MemoryLimit)
	if err != nil {
		return nil, err
	}
	// aceteam-ai/citadel-cli#2203: a refused model_store fails the start naming
	// the reason, before anything touches the container runtime.
	env, err = modelStoreEnvFor(env, serviceName, storeCfg)
	if err != nil {
		return nil, err
	}
	return svcports.ExtraArgsComposeEnv(env, serviceName, service.ExtraArgs)
}

// warnIfOllamaPolicyIgnoredNative prints a warning when an ollama service carries
// an #1209 ollama_max_loaded_models policy but resolved to the NATIVE engine (a
// host-managed ollama, or an explicit type: native) -- there is no compose to
// inject OLLAMA_MAX_LOADED_MODELS into, so the policy is a silent no-op otherwise.
// Both boot-time start paths (runAllServices, startManagedServices) call this
// before startNativeService so an operator sees why their residency cap did not
// take effect (pin `type: docker` to apply it), rather than silent unlimited
// residency on a memory-tight node.
func warnIfOllamaPolicyIgnoredNative(service Service) {
	// aceteam-ai/citadel-cli#2200: extra_args are rendered into the compose
	// command, so a native llamacpp/bonsai never sees them.
	if _, ok := nodeModelStoreConfig().Roots[service.Name]; ok {
		fmt.Printf("   ⚠️  model_store is set but %s resolved to native (no compose volume to mount it into); pin `type: docker` in citadel.yaml to apply it\n", service.Name)
	}
	if service.MemoryLimit != "" {
		fmt.Printf("   ⚠️  memory_limit is set but %s resolved to native (no container to cap); pin `type: docker` in citadel.yaml to apply it\n", service.Name)
	}
	if len(service.ExtraArgs) > 0 {
		fmt.Printf("   ⚠️  extra_args is set but %s resolved to native (no compose command to render into); pin `type: docker` in citadel.yaml to apply them\n", service.Name)
	}
	if service.Name == "ollama" && service.OllamaKeepAlive != nil {
		fmt.Printf("   ⚠️  ollama_keep_alive is set but %s resolved to native (no compose to inject into); pin `type: docker` in citadel.yaml to apply OLLAMA_KEEP_ALIVE\n", service.Name)
	}
	if service.Name == "ollama" && service.OllamaMaxLoadedModels != nil {
		fmt.Printf("   ⚠️  ollama_max_loaded_models is set but %s resolved to native (no compose to inject into); pin `type: docker` in citadel.yaml to apply OLLAMA_MAX_LOADED_MODELS\n", service.Name)
	}
}

// startOllamaPreload kicks off the #1560 best-effort, bounded, asynchronous
// model preload after ollama's compose-up succeeded. Never blocks or fails the
// start.
func startOllamaPreload(serviceName string, service Service) {
	if serviceName != "ollama" || len(service.OllamaPreload) == 0 {
		return
	}
	keepAlive := ""
	if service.OllamaKeepAlive != nil {
		keepAlive = *service.OllamaKeepAlive
	}
	models := append([]string(nil), service.OllamaPreload...)
	go svcports.PreloadOllamaModels(context.Background(), nil, svcports.OllamaPreloadURL, models, keepAlive, Log)
}
