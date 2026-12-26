package nodevault

import (
	"math"
	"unicode"
)

// DefaultE2EThresholdBits is the estimated-entropy bar for the UNQUALIFIED
// "end-to-end encrypted" badge.
//
// Why 60 bits: the badge must not overclaim against the threat this whole
// design targets — offline brute force of a stolen disk, where the attacker
// has the salt, the Argon2id params, AND the pepper file (it sits on the same
// disk). Argon2id raises the cost per guess but not the guess space, so the
// only real defense left is the secret's own entropy. A 6-digit PIN is ~20
// bits (10^6 ≈ 2^20) — trivially exhaustible even at a high KDF cost, so it
// gets a CAVEATED indicator, never the strong claim. ~60 bits (roughly a
// 12–13 char mixed passphrase, or a 5-word passphrase) is the point where the
// combined KDF-cost × guess-space search is infeasible for a realistic
// attacker, so at or above it the unqualified badge is truthful. The exact
// number is a policy knob (Policy.E2EThresholdBits), not a security proof.
const DefaultE2EThresholdBits = 60.0

// estimateEntropyBits returns an estimate of a secret's entropy in bits. Both
// the E2E badge (written into the header by SetPIN and ChangePIN) and the #820
// at-rest refusal (ValidateAtRest) read it, so the two always agree on which
// secrets count as strong.
//
// The base is len x log2(character pool), where the pool is the union of the
// character classes present. That alone over-estimates human-chosen text
// (thirteen repeated lowercase letters scored about 61 bits), so two pattern
// rules lower it (#1651):
//
//   - A character that repeats the previous one, or continues a run of +1 or
//     -1 steps ("abc", "987"), adds predictableCharBits, not a full pool draw.
//   - The total is capped by what an attacker searching only the distinct
//     characters actually used would face: choosing those k characters from
//     the pool, then len draws from k. A secret built from very few distinct
//     characters ("aaaaaaaaaaaaa", "abababababab") scores low however long
//     it is.
//
// It is still an estimate, not a strength guarantee: it knows no dictionary,
// which is why the UI asks for four or more random words.
func estimateEntropyBits(secret string) float64 {
	if secret == "" {
		return 0
	}
	runes := []rune(secret)
	var hasLower, hasUpper, hasDigit, hasSymbol bool
	distinct := make(map[rune]struct{}, len(runes))
	for _, r := range runes {
		distinct[r] = struct{}{}
		switch {
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsDigit(r):
			hasDigit = true
		default:
			hasSymbol = true
		}
	}
	pool := 0
	if hasLower {
		pool += 26
	}
	if hasUpper {
		pool += 26
	}
	if hasDigit {
		pool += 10
	}
	if hasSymbol {
		pool += 32 // rough printable-symbol count
	}
	if pool == 0 {
		return 0
	}
	perChar := math.Log2(float64(pool))

	// Pattern-aware sum: repeats and +/-1 runs are nearly free to guess.
	bits := perChar
	prevDelta := 0
	for i := 1; i < len(runes); i++ {
		delta := int(runes[i]) - int(runes[i-1])
		if delta == 0 || ((delta == 1 || delta == -1) && delta == prevDelta) {
			bits += predictableCharBits
		} else {
			bits += perChar
		}
		prevDelta = delta
	}

	// Distinct-character cap.
	k := len(distinct)
	if k > pool {
		k = pool
	}
	capBits := log2Binomial(pool, k) + float64(len(runes))*math.Log2(float64(k))
	if capBits < bits {
		return capBits
	}
	return bits
}

// predictableCharBits is what a character that repeats the previous one or
// continues a +1 or -1 run adds to the estimate.
const predictableCharBits = 1.0

// log2Binomial returns log2(n choose k), and 0 outside 0 < k < n.
func log2Binomial(n, k int) float64 {
	if k <= 0 || k >= n {
		return 0
	}
	lnFact := func(x int) float64 {
		v, _ := math.Lgamma(float64(x + 1))
		return v
	}
	return (lnFact(n) - lnFact(k) - lnFact(n-k)) / math.Ln2
}
