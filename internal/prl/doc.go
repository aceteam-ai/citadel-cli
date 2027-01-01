// Package prl implements privacy-preserving record linkage for the prl-keygen,
// prl-encode and prl-match template builtins (citadel-cli#2865).
//
// Keys: LoadKey and GenerateKey own which key file may be used. A key is 32
// random bytes in an owner-only file outside the workspace; it is never
// returned. Fingerprint is a truncated HMAC of a fixed constant, never the key.
//
// Encoding: Normalize owns the field rules, Encoder owns the deterministic
// HMAC-SHA256 key, the CLK Bloom filter and the keyed blocking tokens. The
// encoded file (WriteEncoded, ReadEncodedHeader) carries its parameters and the
// key fingerprint in a header line.
//
// Matching: Match owns the exact join, the Dice scoring and the tier rules.
// Report values are numbers, fixed enum words and hashes only: no row id,
// field value or encoding reaches a report or an error.
//
// The construction constants are pinned by testdata/vectors.json; change them
// only together with that file and the platform's reference implementation.
package prl
