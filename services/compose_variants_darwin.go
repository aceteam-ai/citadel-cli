// compose_variants_darwin.go is retained as a migration marker only. The
// darwin-specific compose embeds and the build tag that used to select them
// were removed by citadel-cli#1367; target selection is now data in
// services/variants.go and the embed sources live in compose_variants_cpu.go and
// compose_variants_other.go.
//
// This file deliberately carries no declarations and no build tag. Go still
// applies its historical _darwin.go filename suffix on darwin, so it is an empty
// package file there and ignored on other GOOSes.
package services
