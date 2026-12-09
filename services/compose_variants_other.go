package services

import _ "embed"

// compose_variants_other.go holds the Linux base embed sources referenced by
// EngineVariants (services/variants.go). It is deliberately NOT build-tagged:
// target selection is data at runtime, not a compile-time GOOS switch, so the
// same binary can report and materialise every supported target
// (citadel-cli#1367). The filename is historical.

//go:embed compose/ollama.yml
var ollamaNVIDIACompose string

//go:embed compose/llamacpp.yml
var llamacppNVIDIACompose string
