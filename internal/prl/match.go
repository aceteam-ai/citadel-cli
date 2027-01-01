package prl

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
)

// Tier words. The set is closed.
const (
	TierExact    = "exact"
	TierHigh     = "high"
	TierPossible = "possible"
)

// Matching defaults and bounds.
const (
	DefaultThreshold     = 0.80
	DefaultHighThreshold = 0.90
	MinThreshold         = 0.50
	// DefaultMaxBlockSize skips a blocking token shared by more B rows than
	// this; such a token is too common to narrow the comparison.
	DefaultMaxBlockSize = 5000
)

// MatchOptions configure Match.
type MatchOptions struct {
	Threshold     float64
	HighThreshold float64
	MaxBlockSize  int
	// MaxRows is the cap over both files; 0 is MaxRowsPerRun.
	MaxRows int
}

// Validate checks the thresholds.
func (o MatchOptions) Validate() error {
	if math.IsNaN(o.Threshold) || o.Threshold < MinThreshold || o.Threshold > 1 {
		return fmt.Errorf("%w: threshold must be in [%v, 1]", ErrInvalidParams, MinThreshold)
	}
	if math.IsNaN(o.HighThreshold) || o.HighThreshold < o.Threshold || o.HighThreshold > 1 {
		return fmt.Errorf("%w: high_threshold must be in [threshold, 1]", ErrInvalidParams)
	}
	return nil
}

// MatchStats is what Match observed. It holds counts and scores only.
type MatchStats struct {
	RowsA, RowsB    int
	Tiers           map[string]int
	FuzzyScores     []float64
	BlocksOversized int
}

// CheckHeaders refuses two files that the loaded key did not encode, or that
// were encoded with different parameters.
func CheckHeaders(k *Key, a, b Header) error {
	if k == nil {
		return ErrKeyMissing
	}
	fp := k.Fingerprint()
	if a.KeyFingerprint != b.KeyFingerprint || a.KeyFingerprint != fp {
		return ErrKeyFingerprintMismatch
	}
	if !a.Params.sameEncoding(b.Params) {
		return ErrParameterMismatch
	}
	return nil
}

// Match joins A against B and writes one CSV line per pair to out:
// row_id_a,row_id_b,score,tier. Rows whose deterministic keys are equal are
// exact pairs with score 1; an A row with an exact pair is not scored further.
// Other candidates share a blocking token and are kept when their Dice score
// reaches the threshold.
func Match(k *Key, a, b *EncodedReader, opts MatchOptions, out io.Writer) (MatchStats, error) {
	if err := opts.Validate(); err != nil {
		return MatchStats{}, err
	}
	if err := CheckHeaders(k, a.Header(), b.Header()); err != nil {
		return MatchStats{}, err
	}
	maxRows := opts.MaxRows
	if maxRows <= 0 {
		maxRows = MaxRowsPerRun
	}
	maxBlock := opts.MaxBlockSize
	if maxBlock <= 0 {
		maxBlock = DefaultMaxBlockSize
	}

	var bRecs []Record
	byKey := map[string][]int{}
	byBlock := map[string][]int{}
	for {
		rec, err := b.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return MatchStats{}, err
		}
		if len(bRecs) >= maxRows {
			return MatchStats{}, fmt.Errorf("%w: more than %d rows", ErrRowCap, maxRows)
		}
		i := len(bRecs)
		bRecs = append(bRecs, rec)
		byKey[rec.DetKey] = append(byKey[rec.DetKey], i)
		for _, tok := range rec.Blocks {
			byBlock[tok] = append(byBlock[tok], i)
		}
	}
	stats := MatchStats{RowsB: len(bRecs), Tiers: map[string]int{TierExact: 0, TierHigh: 0, TierPossible: 0}}
	oversized := map[string]bool{}

	w := csv.NewWriter(out)
	if err := w.Write([]string{"row_id_a", "row_id_b", "score", "tier"}); err != nil {
		return MatchStats{}, err
	}
	var cands []int
	for {
		rec, err := a.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return MatchStats{}, err
		}
		stats.RowsA++
		if stats.RowsA+stats.RowsB > maxRows {
			return MatchStats{}, fmt.Errorf("%w: more than %d rows", ErrRowCap, maxRows)
		}
		if exact := byKey[rec.DetKey]; len(exact) > 0 {
			for _, j := range exact {
				if err := w.Write([]string{rec.RowID, bRecs[j].RowID, "1.000000", TierExact}); err != nil {
					return MatchStats{}, err
				}
				stats.Tiers[TierExact]++
			}
			continue
		}
		cands = cands[:0]
		for _, tok := range rec.Blocks {
			idx := byBlock[tok]
			if len(idx) > maxBlock {
				if !oversized[tok] {
					oversized[tok] = true
					stats.BlocksOversized++
				}
				continue
			}
			cands = append(cands, idx...)
		}
		sort.Ints(cands)
		prev := -1
		for _, j := range cands {
			if j == prev {
				continue
			}
			prev = j
			score := Dice(rec.CLK, bRecs[j].CLK)
			if score < opts.Threshold {
				continue
			}
			tier := TierPossible
			if score >= opts.HighThreshold {
				tier = TierHigh
			}
			if err := w.Write([]string{rec.RowID, bRecs[j].RowID, strconv.FormatFloat(score, 'f', 6, 64), tier}); err != nil {
				return MatchStats{}, err
			}
			stats.Tiers[tier]++
			stats.FuzzyScores = append(stats.FuzzyScores, score)
		}
	}
	w.Flush()
	return stats, w.Error()
}
