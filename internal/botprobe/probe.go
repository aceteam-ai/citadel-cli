// Package botprobe owns the signed-in verdict of an unattended bot probe
// (aceteam-ai/citadel-cli#1763, browser runtime epic #1757, slice C5).
//
// A probe runs the bot profile in a bot_probe browser session (C2) and
// observes one navigation: the provider's account page. The verdict is tri-state
// and carries nothing else:
//
//	signed_in  the page stayed on the provider's account host AND landed on
//	           a path only a signed-in profile reaches (positive evidence)
//	signed_out the provider redirected to its sign-in host, or served its
//	           signed-out landing on the account host
//	unknown    anything else (navigation failed, unexpected host, any other
//	           path on the account host such as an interstitial, a consent
//	           or error page, or an error)
//
// Staying on the account host is never enough by itself: a signed-out profile
// can be served a page there too, and a false signed_in is the dangerous
// direction because callers trust the profile. The paths below are the
// provider behavior observed at the time of writing and, per the design of
// record, need live tuning like the Meet selectors. The sign-in host sets match
// platform.IsGoogleSignInURL and platform.IsMicrosoftSignInURL (exact host
// only here, which fails closed).
//
// A Verdict records only the provider, the state and checked_at (UTC). It
// never carries emails, cookies, tokens or any part of the observed URL: the
// final URL is consumed for classification and dropped. The probe never types
// credentials and never puppeteers a signed-in account; it only reads where
// the navigation landed.
package botprobe

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Provider is the account provider a probe checks.
type Provider string

const (
	ProviderGoogle    Provider = "google"
	ProviderMicrosoft Provider = "microsoft"
)

// State is the tri-state verdict.
type State string

const (
	StateSignedIn  State = "signed_in"
	StateSignedOut State = "signed_out"
	StateUnknown   State = "unknown"
)

// Verdict is the whole result of a probe. It is safe to log and to return over
// the wire: provider, state and check time, nothing else.
type Verdict struct {
	Provider  Provider  `json:"provider"`
	State     State     `json:"state"`
	CheckedAt time.Time `json:"checked_at"`
}

// ProbeURL is the page a probe navigates to for this provider: the account
// page, which redirects to the sign-in host when the profile is signed out.
func (p Provider) ProbeURL() (string, error) {
	switch p {
	case ProviderGoogle:
		return "https://myaccount.google.com/", nil
	case ProviderMicrosoft:
		return "https://outlook.office.com/mail/", nil
	default:
		return "", fmt.Errorf("botprobe: unknown provider %q", p)
	}
}

// Navigator observes one navigation and returns the final URL after redirects.
// The browser session runner (C2/C4 wiring) implements it; this package never
// touches the browser itself. Implementations must not surface page content.
type Navigator interface {
	Navigate(ctx context.Context, targetURL string) (finalURL string, err error)
}

// googleSignInHosts are Google's sign-in hosts; landing on one means the
// profile was redirected out of the account page.
var googleSignInHosts = []string{"accounts.google.com"}

// microsoftSignInHosts are Microsoft's sign-in hosts.
var microsoftSignInHosts = []string{
	"login.microsoftonline.com",
	"login.live.com",
	"login.microsoft.com",
}

// Classify maps the final URL of a provider's probe navigation to a state.
// It fails closed to StateUnknown: only the exact provider hosts count, the
// URL must be https without userinfo or a nonstandard port, and the URL is
// never kept, logged or returned.
func Classify(p Provider, finalURL string) State {
	u, err := parseFinalURL(finalURL)
	if err != nil {
		return StateUnknown
	}
	host := strings.ToLower(u.Hostname())
	switch p {
	case ProviderGoogle:
		if hostIn(host, googleSignInHosts) {
			return StateSignedOut
		}
		if host == "myaccount.google.com" {
			return classifyGoogleAccountPath(u.Path)
		}
	case ProviderMicrosoft:
		if hostIn(host, microsoftSignInHosts) {
			return StateSignedOut
		}
		if host == "outlook.office.com" {
			return classifyMicrosoftAccountPath(u.Path)
		}
	}
	return StateUnknown
}

// googleSignedInRoot matches the account home a signed-in profile lands on
// from the probe URL: the root, or the per-account root /u/<n>/ when the
// profile holds more than one account.
var googleSignedInRoot = regexp.MustCompile(`^(/|/u/[0-9]{1,2}/?)$`)

// classifyGoogleAccountPath needs positive evidence for signed_in. A signed-out
// profile is sent from the account home to the /intro landing on the same
// host; every other path (interstitials, consent or error pages, a deep link)
// is unknown.
func classifyGoogleAccountPath(path string) State {
	if path == "" {
		path = "/"
	}
	switch {
	case googleSignedInRoot.MatchString(path):
		return StateSignedIn
	case path == "/intro" || strings.HasPrefix(path, "/intro/"):
		return StateSignedOut
	}
	return StateUnknown
}

// classifyMicrosoftAccountPath needs positive evidence for signed_in: the
// mailbox app under /mail, which a signed-out profile never reaches (it is
// redirected to a sign-in host). Every other path on the host is unknown.
func classifyMicrosoftAccountPath(path string) State {
	if path == "/mail" || strings.HasPrefix(path, "/mail/") {
		return StateSignedIn
	}
	return StateUnknown
}

// Check runs one probe: navigate to the provider's account page through nav
// and classify where it landed. A navigation error is reported AND yields an
// unknown verdict, so callers can log the failure without inventing a state.
// now supplies checked_at; nil means time.Now. The error text never contains
// the observed URL or any page content.
func Check(ctx context.Context, nav Navigator, p Provider, now func() time.Time) (Verdict, error) {
	if now == nil {
		now = time.Now
	}
	v := Verdict{Provider: p, State: StateUnknown, CheckedAt: now().UTC()}
	target, err := p.ProbeURL()
	if err != nil {
		return v, err
	}
	if nav == nil {
		return v, errors.New("botprobe: no navigator")
	}
	finalURL, err := nav.Navigate(ctx, target)
	if err != nil {
		return v, fmt.Errorf("botprobe: probe navigation for %s failed", p)
	}
	v.State = Classify(p, finalURL)
	return v, nil
}

func parseFinalURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		return nil, errors.New("botprobe: unexpected final url")
	}
	if pp := u.Port(); pp != "" && pp != "443" {
		return nil, errors.New("botprobe: unexpected final port")
	}
	return u, nil
}

func hostIn(host string, hosts []string) bool {
	for _, h := range hosts {
		if host == h {
			return true
		}
	}
	return false
}
