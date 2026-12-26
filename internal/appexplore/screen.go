package appexplore

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
)

// Node is one accessibility element of a snapshot. It mirrors the normalized
// tree a driver reports.
type Node struct {
	// Ref names the element for the driver's Tap and Type in this snapshot.
	Ref     string
	Role    string
	ID      string
	Label   string
	Value   string
	Enabled bool
	Traits  []string
	Secure  bool
	// Children are the element's children in document order.
	Children []*Node
}

// SameScreenThreshold is the Jaccard similarity of two skeletons at or above
// which they count as one screen.
const SameScreenThreshold = 0.85

// actionableRoles are the roles the explorer may tap or type into.
var actionableRoles = map[string]bool{
	"Button": true, "Cell": true, "Link": true, "Switch": true, "Toggle": true,
	"Tab": true, "MenuItem": true, "SegmentedControl": true,
	"TextField": true, "SecureTextField": true, "SearchField": true, "TextView": false,
}

// textEntryRoles take a type action rather than a tap.
var textEntryRoles = map[string]bool{
	"TextField": true, "SecureTextField": true, "SearchField": true,
}

// contentRoles carry page content (message bodies, times, counts) whose
// text is not part of a screen's identity.
var contentRoles = map[string]bool{
	"StaticText": true, "TextView": true, "Image": true,
}

// Element is one actionable element of a screen.
type Element struct {
	// Key identifies the element within its screen across snapshots.
	Key    string
	Role   string
	ID     string
	Label  string
	Traits []string
	Secure bool
	// Ref is the driver ref in the snapshot the element was read from.
	Ref string
}

// TextEntry reports whether the element takes a type action.
func (e Element) TextEntry() bool { return e.Secure || textEntryRoles[e.Role] }

// Screen is one normalized snapshot.
type Screen struct {
	// Hash is the SHA-256 of the normalized skeleton.
	Hash string
	// tokens is the skeleton as a multiset (each token carries its
	// occurrence number), used for Jaccard similarity.
	tokens   map[string]bool
	Elements []Element
}

// normalizeText drops dynamic parts of a label: digit runs become "#" and
// whitespace is collapsed.
func normalizeText(s string) string {
	var b strings.Builder
	inDigits := false
	for _, r := range strings.ToLower(s) {
		if r >= '0' && r <= '9' {
			if !inDigits {
				b.WriteByte('#')
			}
			inDigits = true
			continue
		}
		inDigits = false
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func isActionable(n *Node) bool {
	if !n.Enabled {
		return false
	}
	if actionableRoles[n.Role] || n.Secure {
		return true
	}
	for _, t := range n.Traits {
		switch strings.ToLower(t) {
		case "button", "link":
			return true
		}
	}
	return false
}

// Normalize turns a snapshot into a screen: a skeleton of roles,
// identifiers and the labels of actionable elements, with values and content
// text dropped, plus the actionable elements in document order.
func Normalize(root *Node) *Screen {
	s := &Screen{tokens: map[string]bool{}}
	var skel []string
	count := map[string]int{}
	keyCount := map[string]int{}
	var walk func(n *Node, depth int)
	walk = func(n *Node, depth int) {
		if n == nil {
			return
		}
		label := ""
		act := isActionable(n)
		if act || !contentRoles[n.Role] {
			label = normalizeText(n.Label)
		}
		tok := n.Role + "|" + n.ID + "|" + label
		skel = append(skel, strconv.Itoa(depth)+":"+tok)
		count[tok]++
		s.tokens[tok+"#"+strconv.Itoa(count[tok])] = true
		if act {
			base := tok
			keyCount[base]++
			key := base
			if keyCount[base] > 1 {
				key = base + "|" + strconv.Itoa(keyCount[base])
			}
			s.Elements = append(s.Elements, Element{
				Key: key, Role: n.Role, ID: n.ID, Label: n.Label,
				Traits: append([]string(nil), n.Traits...), Secure: n.Secure, Ref: n.Ref,
			})
		}
		for _, c := range n.Children {
			walk(c, depth+1)
		}
	}
	walk(root, 0)
	sum := sha256.Sum256([]byte(strings.Join(skel, "\n")))
	s.Hash = hex.EncodeToString(sum[:])
	return s
}

// Similarity is the Jaccard similarity of two screens' skeletons.
func Similarity(a, b *Screen) float64 {
	if a.Hash == b.Hash {
		return 1
	}
	if len(a.tokens) == 0 && len(b.tokens) == 0 {
		return 1
	}
	inter := 0
	for t := range a.tokens {
		if b.tokens[t] {
			inter++
		}
	}
	union := len(a.tokens) + len(b.tokens) - inter
	return float64(inter) / float64(union)
}

// screenRecord is a screen the run has seen.
type screenRecord struct {
	id     string
	screen *Screen
	// elements by key with the status of each: untried, tried or blocked.
	status map[string]string
	info   map[string]Element
	// present contains only keys from the most recently observed snapshot.
	present map[string]bool
	order   []string
	shot    string
}

// Element statuses.
const (
	statusUntried = "untried"
	statusTried   = "tried"
	statusBlocked = "blocked"
)

// merge adds elements first seen in s to the record's frontier.
func (r *screenRecord) merge(s *Screen) {
	r.present = make(map[string]bool, len(s.Elements))
	for _, e := range s.Elements {
		r.present[e.Key] = true
		if _, ok := r.status[e.Key]; !ok {
			r.status[e.Key] = statusUntried
			r.order = append(r.order, e.Key)
		}
		r.info[e.Key] = e
	}
}

// frontier returns the untried elements in first-seen order.
func (r *screenRecord) frontier() []string {
	var out []string
	for _, k := range r.order {
		if r.present[k] && r.status[k] == statusUntried {
			out = append(out, k)
		}
	}
	return out
}

// screenSet identifies screens by fingerprint.
type screenSet struct {
	records []*screenRecord
}

// match returns the known screen s is, or nil. An exact hash wins; otherwise
// the most similar screen at or above the threshold, earliest on a tie.
func (ss *screenSet) match(s *Screen) *screenRecord {
	var best *screenRecord
	bestSim := 0.0
	for _, r := range ss.records {
		if r.screen.Hash == s.Hash {
			return r
		}
	}
	for _, r := range ss.records {
		if sim := Similarity(r.screen, s); sim >= SameScreenThreshold && sim > bestSim {
			best, bestSim = r, sim
		}
	}
	return best
}

func (ss *screenSet) add(s *Screen) *screenRecord {
	r := &screenRecord{
		id:      "s" + leftPad(len(ss.records)+1),
		screen:  s,
		status:  map[string]string{},
		info:    map[string]Element{},
		present: map[string]bool{},
	}
	r.merge(s)
	ss.records = append(ss.records, r)
	return r
}

func leftPad(n int) string {
	s := strconv.Itoa(n)
	for len(s) < 3 {
		s = "0" + s
	}
	return s
}

// findMarker reports whether any identifier equals marker or a label matches
// after normalizing dynamic digit runs.
func findMarker(n *Node, marker string) bool {
	if n == nil {
		return false
	}
	if n.ID == marker || marker != "" && normalizeText(n.Label) == normalizeText(marker) {
		return true
	}
	for _, c := range n.Children {
		if findMarker(c, marker) {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
