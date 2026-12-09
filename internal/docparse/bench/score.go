package bench

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/docparse"
)

// MaxSimilarityRunes bounds each side of the edit-distance comparison. The
// distance is O(n*m) time; a page past this is recorded as unscored rather than
// truncated (a truncated score would be a different, flattering number).
const MaxSimilarityRunes = 12000

var (
	htmlTagRE     = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9_:.-]*(\s[^<>\n]*)?/?>|<![^<>\n]*>`)
	tableSepRowRE = regexp.MustCompile(`(?m)^[ \t]*\|?[ \t]*:?-{2,}:?[ \t]*(\|[ \t]*:?-{2,}:?[ \t]*)*\|?[ \t]*$`)
	listMarkerRE  = regexp.MustCompile(`(?m)^[ \t]*([-*+]|[0-9]+[.)])[ \t]+`)
	escapeRE      = regexp.MustCompile("\\\\([\\\\`*_{}\\[\\]()#+\\-.!|<>~])")
	blockQuoteRE  = regexp.MustCompile(`(?m)^[ \t]*(>[ \t]?)+`)
	mdPunctRE     = regexp.MustCompile("[#*_|`~]")
)

// NormalizeText reduces Markdown (or an engine's table markup) to plain words
// so that the same content written with different markup compares equal: HTML
// and DocLang-style tags are dropped (only tag-shaped tokens on one line, so a
// literal "a < b" in prose survives), table separator rows, list markers and
// Markdown punctuation are removed, text is lower-cased and runs of whitespace
// become one space. It deliberately ignores structure, which is why the
// similarity score is a text proxy and not a layout score.
func NormalizeText(s string) string {
	s = htmlTagRE.ReplaceAllString(s, " ")
	s = tableSepRowRE.ReplaceAllString(s, " ")
	s = blockQuoteRE.ReplaceAllString(s, "")
	s = listMarkerRE.ReplaceAllString(s, "")
	s = escapeRE.ReplaceAllString(s, "$1")
	s = mdPunctRE.ReplaceAllString(s, " ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// Levenshtein returns the edit distance between a and b in runes, using two
// rows of memory.
func Levenshtein(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	if len(b) > len(a) {
		a, b = b, a
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// Similarity is 1 - editDistance/max(len) over the normalized texts of an
// engine's Markdown and the ground truth, so 1 is identical and 0 shares
// nothing. ok is false, with a reason, when the ground truth normalizes to
// nothing (there is nothing to compare against) or either side exceeds
// MaxSimilarityRunes.
func Similarity(output, groundTruth string) (score float64, ok bool, skipped string) {
	g := []rune(NormalizeText(groundTruth))
	if len(g) == 0 {
		return 0, false, "ground truth has no text"
	}
	o := []rune(NormalizeText(output))
	if len(g) > MaxSimilarityRunes || len(o) > MaxSimilarityRunes {
		return 0, false, "text too long to compare"
	}
	d := Levenshtein(o, g)
	return round3(1 - float64(d)/float64(max(len(o), len(g)))), true, ""
}

var (
	pipeSepRowRE = regexp.MustCompile(`(?m)^[ \t]*\|?[ \t]*:?-{3,}:?[ \t]*(\|[ \t]*:?-{3,}:?[ \t]*)+\|?[ \t]*$|^[ \t]*\|[ \t]*:?-{3,}:?[ \t]*\|[ \t]*$`)
	htmlTableRE  = regexp.MustCompile(`(?i)<(table|otsl)[\s>]`)
)

// MarkdownHasTable reports whether s holds a table: a Markdown pipe table (a
// header separator row) or an HTML/OTSL table element.
func MarkdownHasTable(s string) bool {
	return pipeSepRowRE.MatchString(s) || htmlTableRE.MatchString(s)
}

// ResponseHasTable reports whether a parse result contains a table, as a table
// block or as table markup in the Markdown.
func ResponseHasTable(r *docparse.Response) bool {
	for _, b := range r.Blocks {
		if b.Type == docparse.BlockTable {
			return true
		}
	}
	return MarkdownHasTable(r.Markdown)
}

// Percentile returns the p-th percentile (0 < p <= 100) of values by the
// nearest-rank method: the smallest value with at least p percent of the
// values at or below it. It returns ok false for no values.
func Percentile(values []float64, p float64) (float64, bool) {
	if len(values) == 0 {
		return 0, false
	}
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	rank := int(math.Ceil(p / 100 * float64(len(s))))
	rank = min(max(rank, 1), len(s))
	return s[rank-1], true
}

func mean(values []float64) (float64, bool) {
	if len(values) == 0 {
		return 0, false
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values)), true
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
