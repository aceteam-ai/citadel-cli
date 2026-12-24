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
	ResourceType  string
	HasBody       bool
	TopLevel      bool
	TopLevelKnown bool
	CORSPreflight bool
	GrantedSites  map[string]struct{}
	// ContentType is the request's Content-Type header. Only BuildApproval
	// reads it, to parse the body for the viewer.
	ContentType string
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
	case "Ping", "CSPViolationReport", "Report":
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
	domain := browserurl.RegistrableDomain(f.URL)
	if domain == browserurl.UnknownDomain {
		return Refuse
	}
	if _, ok := f.GrantedSites[strings.ToLower(u.Scheme)+"://"+domain]; !ok {
		return Hold
	}
	return Allow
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
