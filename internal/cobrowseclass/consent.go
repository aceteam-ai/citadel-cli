package cobrowseclass

// The consent-banner rule (LD7): a control that only accepts or rejects a
// cookie or consent banner is fill, not commit, even though "accept", "agree"
// and "allow" are commit words elsewhere. It is versioned data: extend these
// lists and bump RuleVersion.

// consentVerbs is what the control must do. At least one must appear.
var consentVerbs = map[string]bool{
	"accept": true, "reject": true, "allow": true, "deny": true, "decline": true,
	"agree": true, "ok": true, "okay": true, "understand": true, "got": true,
	"dismiss": true, "refuse": true,
}

// consentFiller may appear beside a verb; any other word disqualifies the
// label, so "Accept and pay" or "Agree to the terms of sale" stays a commit.
var consentFiller = map[string]bool{
	"all": true, "only": true, "necessary": true, "essential": true, "required": true,
	"strictly": true, "cookie": true, "cookies": true, "it": true, "i": true,
	"and": true, "close": true, "optional": true, "non": true, "the": true,
}

// consentLabelMarkers make a label self-evidently about cookies.
var consentLabelMarkers = map[string]bool{"cookie": true, "cookies": true}

// consentContainerMarkers are words in an ancestor's id, class, role or label
// (the probe's container hint) that mark a consent banner.
var consentContainerMarkers = map[string]bool{
	"cookie": true, "cookies": true, "consent": true, "gdpr": true, "cmp": true,
	"onetrust": true, "didomi": true, "cookiebot": true, "usercentrics": true,
	"quantcast": true, "trustarc": true,
}

// ConsentControl reports whether a control labelled label, inside an ancestor
// described by container, accepts or rejects a cookie or consent banner. The
// label must consist only of consent words; a bare "Accept" also needs a
// consent container.
func ConsentControl(label, container string) bool {
	w := words(label)
	if len(w) == 0 || len(w) > 6 {
		return false
	}
	verb, marked := false, false
	for _, x := range w {
		switch {
		case consentVerbs[x]:
			verb = true
		case consentFiller[x]:
		default:
			return false
		}
		if consentLabelMarkers[x] {
			marked = true
		}
	}
	if !verb {
		return false
	}
	if marked {
		return true
	}
	for _, x := range words(container) {
		if consentContainerMarkers[x] {
			return true
		}
	}
	return false
}
