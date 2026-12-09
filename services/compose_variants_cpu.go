package services

import _ "embed"

// compose_variants_cpu.go holds the CPU/arm64 embed sources referenced by
// EngineVariants (services/variants.go) for both darwin-cpu and linux-cpu.
// These templates used to be swapped in only on a darwin build; citadel-cli#1367
// made the choice per-hardware data so a Linux host with no NVIDIA GPU selects
// the same CPU templates at runtime. The historical .darwin.yml filenames are
// shared by both targets.

//go:embed compose/ollama.darwin.yml
var ollamaCPUCompose string

//go:embed compose/llamacpp.darwin.yml
var llamacppCPUCompose string
