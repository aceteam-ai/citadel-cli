package effectguard

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"net/url"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

type Decision string

const (
	Allow  Decision = "allow"
	Hold   Decision = "hold"
	Refuse Decision = "refuse"
)

// RequestFacts contains browser-observed request metadata. TopLevelKnown must
// be true before a navigation can be released as a granted-site navigation.
type RequestFacts struct {
	Method        string
	URL           string
	ContentType   string
	ResourceType  string
	HasBody       bool
	TopLevel      bool
	TopLevelKnown bool
	CORSPreflight bool
	GrantedSites  map[string]struct{}
}

// Summary is safe for status and audit. It has no path, query, headers or body.
type Summary struct {
	Decision     Decision `json:"decision"`
	Method       string   `json:"method"`
	Origin       string   `json:"origin"`
	ResourceType string   `json:"resource_type"`
}

func Summarize(f RequestFacts) Summary {
	u, err := url.Parse(f.URL)
	origin := ""
	if err == nil && len(u.Host) <= 255 && (u.Scheme == "http" || u.Scheme == "https") {
		origin = strings.ToLower(u.Scheme + "://" + u.Host)
	}
	method := strings.ToUpper(f.Method)
	if len(method) > 16 {
		method = ""
	}
	resource := f.ResourceType
	if len(resource) > 32 {
		resource = ""
	}
	return Summary{Decision: Classify(f), Method: method, Origin: origin, ResourceType: resource}
}

// Classify is conservative when the browser cannot prove a request's frame
// role or web destination. Callers may observe this result without enforcing
// it while browser coverage is being measured.
func Classify(f RequestFacts) Decision {
	u, err := url.Parse(f.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return Refuse
	}
	switch f.ResourceType {
	case "Ping", "CSPViolationReport", "Report", "Prefetch":
		return Refuse
	}
	method := strings.ToUpper(f.Method)
	if method == "OPTIONS" && f.CORSPreflight && !f.HasBody {
		return Allow
	}
	if f.HasBody || (method != "GET" && method != "HEAD") {
		return Hold
	}
	if !f.TopLevelKnown {
		return Hold
	}
	if !f.TopLevel {
		return Allow
	}
	if browserurl.RegistrableDomain(f.URL) == browserurl.UnknownDomain {
		return Refuse
	}
	if !GrantedSite(f.URL, f.GrantedSites) {
		return Hold
	}
	return Allow
}

// GrantedSite reports whether rawURL is an http or https URL whose schemeful
// registrable domain is one of sites. Classify applies it to a top-level
// navigation, and a guarded session start applies it to the start URL, so a
// guarded session never opens on a page outside its grant.
func GrantedSite(rawURL string, sites map[string]struct{}) bool {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return false
	}
	domain := browserurl.RegistrableDomain(rawURL)
	if domain == browserurl.UnknownDomain {
		return false
	}
	_, ok := sites[strings.ToLower(u.Scheme)+"://"+domain]
	return ok
}

// Fingerprint binds one held request to the session, browser generation and
// exact request bytes without retaining those bytes in an audit or status.
func Fingerprint(key [32]byte, session, request string, generation uint64, method, rawURL string, body []byte) [32]byte {
	h := hmac.New(sha256.New, key[:])
	writeField(h, []byte("citadel-effect-v1"))
	writeField(h, []byte(session))
	writeField(h, []byte(request))
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], generation)
	writeField(h, n[:])
	writeField(h, []byte(strings.ToUpper(method)))
	writeField(h, []byte(rawURL))
	sum := sha256.Sum256(body)
	writeField(h, sum[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

type writer interface{ Write([]byte) (int, error) }

func writeField(w writer, value []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(value)))
	_, _ = w.Write(n[:])
	_, _ = w.Write(value)
}
