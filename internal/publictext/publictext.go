// Package publictext scans text that is about to be posted to public
// surfaces (issues, pull requests, comments) for private details that must
// never appear there: co-browse session ids, node ids, private IPv4 ranges,
// internal-only hostnames, and names from a local denylist.
//
// Findings deliberately carry no copy of the matched text, so callers can
// report the category and line number without echoing the private detail.
package publictext

import (
	"bufio"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Category names reported by Scan and accepted by --allow.
const (
	CategoryCobrowseSession = "cobrowse-session"
	CategoryNodeID          = "node-id"
	CategoryPrivateIP       = "private-ip"
	CategoryInternalHost    = "internal-hostname"
	CategoryDenylist        = "denylist"
)

// Finding is one match. It intentionally has no field holding the matched
// text; that text may be private and must never be echoed or logged.
type Finding struct {
	Category string
	Line     int // 1-based line number in the scanned text
}

type rule struct {
	category string
	re       *regexp.Regexp
}

var rules = []rule{
	// Co-browse session id: cb- followed by at least 12 hex characters.
	{CategoryCobrowseSession, regexp.MustCompile(`(?i)\bcb-[0-9a-f]{12,}`)},
	// "node <digits>" (also node#<digits>).
	{CategoryNodeID, regexp.MustCompile(`(?i)\bnode\b[\s#-]{0,3}\d+\b`)},
	// A bare 4-digit number next to the word node (either side).
	{CategoryNodeID, regexp.MustCompile(`(?i)\b\d{4}\b[^\d\n]{0,4}\bnode\b`)},
	// Hostnames under the internal-only TLDs.
	{CategoryInternalHost, regexp.MustCompile(`(?i)\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:internal|local)\b`)},
	// IPv4 literal, range-checked in Scan.
	{CategoryPrivateIP, regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)},
}

// isPrivateIPv4 reports whether a dotted-quad literal falls in RFC 1918 or
// the RFC 6598 carrier-grade NAT range (100.64.0.0/10). Malformed octets
// (values above 255) are treated as not-an-IP and never flagged.
func isPrivateIPv4(s string) bool {
	var o [4]int
	for i, part := range strings.Split(s, ".") {
		v, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		o[i] = v
	}
	for _, v := range o {
		if v > 255 {
			return false
		}
	}
	switch {
	case o[0] == 10:
		return true
	case o[0] == 172 && o[1] >= 16 && o[1] <= 31:
		return true
	case o[0] == 192 && o[1] == 168:
		return true
	case o[0] == 100 && o[1] >= 64 && o[1] <= 127:
		return true
	}
	return false
}

// Scan reports every private detail in text. Findings are deduplicated per
// (category, line) and returned in line order.
func Scan(text string, denylist []string) []Finding {
	type seenKey struct {
		category string
		line     int
	}
	seen := map[seenKey]bool{}
	var out []Finding
	add := func(category string, line int) {
		k := seenKey{category, line}
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, Finding{Category: category, Line: line})
	}

	lower := make([]string, len(denylist))
	for i, term := range denylist {
		lower[i] = strings.ToLower(term)
	}

	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		text := sc.Text()
		for _, r := range rules {
			if r.category == CategoryPrivateIP {
				for _, m := range r.re.FindAllString(text, -1) {
					if isPrivateIPv4(m) {
						add(CategoryPrivateIP, line)
					}
				}
				continue
			}
			if r.re.MatchString(text) {
				add(r.category, line)
			}
		}
		lowerLine := strings.ToLower(text)
		for _, term := range lower {
			if term != "" && strings.Contains(lowerLine, term) {
				add(CategoryDenylist, line)
				break
			}
		}
	}
	return out
}

// LoadDenylist reads one term per line from path. Blank lines and lines
// starting with '#' are ignored; terms are trimmed. A missing file is not
// an error: the denylist is optional and lives outside the repo.
func LoadDenylist(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var terms []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		term := strings.TrimSpace(sc.Text())
		if term == "" || strings.HasPrefix(term, "#") {
			continue
		}
		terms = append(terms, term)
	}
	return terms, sc.Err()
}
