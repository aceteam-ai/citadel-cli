package nodevault

import (
	"errors"
	"math"
	"testing"
)

// TestEstimateEntropyPatterns pins #1651: repeated, alternating and sequential
// text no longer clears the 60-bit bar, while random-word passphrases still do.
func TestEstimateEntropyPatterns(t *testing.T) {
	weak := []string{
		"aaaaaaaaaaaaa",          // the issue's example: was about 61 bits
		"aaaaaaaaaaaaaaaaaaaaaa", // longer does not help
		"abababababababab",
		"abcabcabcabcabcabc",
		"abcdefghijklmnopqrstu",
		"zyxwvutsrqponmlkjih",
		"1234567890123456789",
		"AAAAAAAAAAAA1111111!",
		"654321",
	}
	for _, s := range weak {
		if bits := estimateEntropyBits(s); bits >= DefaultE2EThresholdBits {
			t.Errorf("%q estimated %.1f bits, want below %.0f", s, bits, DefaultE2EThresholdBits)
		}
		if err := ValidateAtRest(s, DefaultPolicy()); !errors.Is(err, ErrWeakSecret) {
			t.Errorf("ValidateAtRest(%q) = %v, want ErrWeakSecret", s, err)
		}
	}
	strong := []string{
		"correct-horse-battery-staple-9",
		"correct horse battery staple",
		"maple tundra violin oxygen",
		"Tr0ub4dor&3xQz!pL",
	}
	for _, s := range strong {
		if bits := estimateEntropyBits(s); bits < DefaultE2EThresholdBits {
			t.Errorf("%q estimated %.1f bits, want at least %.0f", s, bits, DefaultE2EThresholdBits)
		}
	}
}

// TestEstimateEntropyNeverAboveBase: the pattern rules only ever lower the old
// len x log2(pool) estimate.
func TestEstimateEntropyNeverAboveBase(t *testing.T) {
	for _, s := range []string{"a", "ab", "aZ9!", "correct horse battery staple", "qwertyuiop", "🙂🙂x"} {
		runes := []rune(s)
		got := estimateEntropyBits(s)
		// Every case above has at most lower+upper+digit+symbol = 94.
		if base := float64(len(runes)) * math.Log2(94); got > base+1e-9 {
			t.Errorf("%q: %.2f bits exceeds the base bound %.2f", s, got, base)
		}
		if got < 0 || math.IsNaN(got) || math.IsInf(got, 0) {
			t.Errorf("%q: estimate %.2f is not a finite non-negative number", s, got)
		}
	}
	if got := estimateEntropyBits(""); got != 0 {
		t.Errorf("empty secret: %.2f bits, want 0", got)
	}
}

// TestBadgeAndAtRestAgree: a secret the new estimate rejects at rest never gets
// the unqualified badge either, because both read the same estimate.
func TestBadgeAndAtRestAgree(t *testing.T) {
	v := newTestVault(t)
	mustSet(t, v, "aaaaaaaaaaaaa")
	if st := v.Status(); st.MeetsThreshold {
		t.Fatalf("repeated-letter secret got the E2E badge (%.1f bits)", st.EntropyBits)
	}
	if _, err := v.UnlockAtRest("aaaaaaaaaaaaa", DefaultPolicy()); !errors.Is(err, ErrWeakSecret) {
		t.Fatalf("UnlockAtRest on repeated-letter secret = %v, want ErrWeakSecret", err)
	}
}
