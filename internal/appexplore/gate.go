package appexplore

import (
	"strings"
	"unicode"
)

// DefaultDeny is the built-in deny list. A single-word term generally matches
// a word prefix ("delete" matches "Deleted"). Short action words match only
// the word and its common verb forms, so "pay" does not match "Payments".
// A multi-word term matches those exact words in order, or the
// words joined ("sign out" also matches "Signout").
var DefaultDeny = []string{
	"purchase", "buy", "pay", "subscribe", "delete", "remove", "send", "post",
	"share", "publish", "call", "report", "block", "sign out", "log out",
}

// Gate reasons. Each is reported to the chooser and recorded as an event.
const (
	ReasonDenied       = "denied"
	ReasonSecureField  = "secure_field"
	ReasonNotFixture   = "not_a_fixture"
	ReasonNotOnScreen  = "not_on_screen"
	ReasonAlreadyTried = "already_tried"
)

// Gate is the deterministic safety gate between the chooser and the driver.
type Gate struct {
	deny     [][]string
	override map[string]bool
	fixtures map[string]string
}

// NewGate builds the gate for a profile.
func NewGate(p *Profile) *Gate {
	g := &Gate{override: map[string]bool{}, fixtures: p.Fixtures}
	for _, t := range append(append([]string(nil), DefaultDeny...), p.DenyExtra...) {
		if w := words(t); len(w) > 0 {
			g.deny = append(g.deny, w)
		}
	}
	for _, a := range p.AllowOverride {
		if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
			g.override[s] = true
		}
	}
	return g
}

// words splits text into lowercase alphanumeric words. Camel case is split,
// so an identifier such as "deleteButton" yields "delete" and "button".
func words(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	var prev rune
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if unicode.IsUpper(r) && unicode.IsLower(prev) {
				flush()
			}
			cur = append(cur, r)
		default:
			flush()
		}
		prev = r
	}
	flush()
	return out
}

func matchTerm(ws, term []string) bool {
	if len(term) == 1 {
		for _, w := range ws {
			switch term[0] {
			case "pay", "buy", "call", "post":
				if w == term[0] || w == term[0]+"s" || w == term[0]+"ing" || w == term[0]+"ed" {
					return true
				}
				if term[0] == "pay" && w == "paid" || term[0] == "buy" && w == "bought" {
					return true
				}
				continue
			}
			if strings.HasPrefix(w, term[0]) {
				return true
			}
		}
		return false
	}
	joined := strings.Join(term, "")
	for i := range ws {
		if strings.HasPrefix(ws[i], joined) {
			return true
		}
		if i+len(term) > len(ws) {
			continue
		}
		ok := true
		for j, t := range term {
			if ws[i+j] != t {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// denied reports whether an element's label, identifier, role or traits
// match the deny list. An exact allow_override label lets it through.
func (g *Gate) denied(e Element) bool {
	if g.override[strings.ToLower(strings.TrimSpace(e.Label))] && e.Label != "" {
		return false
	}
	fields := []string{e.Label, e.ID, e.Role}
	fields = append(fields, e.Traits...)
	for _, f := range fields {
		ws := words(f)
		for _, t := range g.deny {
			if matchTerm(ws, t) {
				return true
			}
		}
	}
	return false
}

// Check decides whether an action on e may run. For a text entry element
// fixture must name a profile fixture; the text sent is that fixture's value.
// It returns "" when the action may run, else the reason it is blocked.
func (g *Gate) Check(e Element, fixture string) (reason string) {
	if e.Secure {
		return ReasonSecureField
	}
	if g.denied(e) {
		return ReasonDenied
	}
	if e.TextEntry() {
		if _, ok := g.fixtures[fixture]; !ok || fixture == "" {
			return ReasonNotFixture
		}
	}
	return ""
}
