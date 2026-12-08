// Package bench is the document-parse benchmark harness (citadel-cli#2298,
// slice 4). It runs one set of page images through each chosen document_parse
// engine and model, one page at a time, and reports per-page records and a
// per-engine summary that a reader can reproduce.
//
// The package owns the measuring and the reporting. Everything that touches the
// machine is injected so the loop is testable without a GPU or an engine:
//
//   - Target makes an engine ready and hands back the docparse.Backend to call.
//     ManagedTarget starts the engine through a Controller (the node's own start
//     path, wired in cmd); URLTarget aims at an engine that is already running on
//     a loopback port.
//   - Config.GPU reads nvidia-smi (QueryNvidiaSMI is the production reader).
//
// What the numbers are and are not is written down in
// docs/document-parse-benchmark.md; the short version is that similarity is a
// rough text proxy, not a layout score, and that vLLM preallocates its share of
// VRAM, so peak memory mostly reflects the engine's configured fraction.
package bench
