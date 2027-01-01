package effectguard

import (
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	grants := map[string]struct{}{"https://example.com": {}}
	tests := []struct {
		name string
		f    RequestFacts
		want Decision
	}{
		{"same site page", RequestFacts{Method: "GET", URL: "https://shop.example.com/", TopLevel: true, TopLevelKnown: true, GrantedSites: grants}, Allow},
		{"http is another site", RequestFacts{Method: "GET", URL: "http://shop.example.com/", TopLevel: true, TopLevelKnown: true, GrantedSites: grants}, Hold},
		{"private suffix other site", RequestFacts{Method: "GET", URL: "https://other.github.io/", TopLevel: true, TopLevelKnown: true, GrantedSites: grants}, Hold},
		{"off site page", RequestFacts{Method: "HEAD", URL: "https://other.example.org/", TopLevel: true, TopLevelKnown: true, GrantedSites: grants}, Hold},
		{"off site image", RequestFacts{Method: "GET", URL: "https://other.example.org/a.png", TopLevelKnown: true, GrantedSites: grants}, Allow},
		{"unknown frame", RequestFacts{Method: "GET", URL: "https://shop.example.com/", GrantedSites: grants}, Hold},
		{"form post", RequestFacts{Method: "POST", URL: "https://shop.example.com/pay", TopLevel: true, TopLevelKnown: true, GrantedSites: grants}, Hold},
		{"body on get", RequestFacts{Method: "GET", URL: "https://shop.example.com/pay", HasBody: true, TopLevelKnown: true, GrantedSites: grants}, Hold},
		{"preflight", RequestFacts{Method: "OPTIONS", URL: "https://other.example.org/", CORSPreflight: true, GrantedSites: grants}, Allow},
		{"ordinary options", RequestFacts{Method: "OPTIONS", URL: "https://other.example.org/", GrantedSites: grants}, Hold},
		{"ping", RequestFacts{Method: "POST", URL: "https://shop.example.com/ping", ResourceType: "Ping", GrantedSites: grants}, Refuse},
		{"prefetch", RequestFacts{Method: "GET", URL: "https://shop.example.com/pay", ResourceType: "Prefetch", TopLevelKnown: true, GrantedSites: grants}, Refuse},
		{"browser report", RequestFacts{Method: "POST", URL: "https://shop.example.com/report", ResourceType: "Report", GrantedSites: grants}, Refuse},
		{"non web", RequestFacts{Method: "GET", URL: "file:///tmp/x", GrantedSites: grants}, Refuse},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Classify(tt.f); got != tt.want {
				t.Fatalf("Classify = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFingerprintBindsRequestAndBody(t *testing.T) {
	key := [32]byte{1, 2, 3}
	first := Fingerprint(key, "session", "request", 1, "POST", "https://example.com/submit", []byte("one"))
	for _, changed := range [][32]byte{
		Fingerprint([32]byte{4, 5, 6}, "session", "request", 1, "POST", "https://example.com/submit", []byte("one")),
		Fingerprint(key, "other", "request", 1, "POST", "https://example.com/submit", []byte("one")),
		Fingerprint(key, "session", "other", 1, "POST", "https://example.com/submit", []byte("one")),
		Fingerprint(key, "session", "request", 2, "POST", "https://example.com/submit", []byte("one")),
		Fingerprint(key, "session", "request", 1, "GET", "https://example.com/submit", []byte("one")),
		Fingerprint(key, "session", "request", 1, "POST", "https://example.com/other", []byte("one")),
		Fingerprint(key, "session", "request", 1, "POST", "https://example.com/submit", []byte("two")),
	} {
		if changed == first {
			t.Fatal("request mutation kept the same fingerprint")
		}
	}
}

func TestSummaryOmitsRequestSecrets(t *testing.T) {
	f := RequestFacts{
		Method: "POST", URL: "https://example.com/submit?token=secret",
		ResourceType: "XHR", HasBody: true,
	}
	got := Summarize(f)
	if got.Decision != Hold || got.Origin != "https://example.com" || got.Method != "POST" {
		t.Fatalf("summary = %+v", got)
	}
	if strings.Contains(got.Origin, "submit") || strings.Contains(got.Origin, "secret") {
		t.Fatal("summary retained path or query")
	}
}

func TestGrantedSiteMatchesClassifierTopLevelRule(t *testing.T) {
	sites := map[string]struct{}{"https://example.com": {}, "http://allowed.test": {}}
	for raw, want := range map[string]bool{
		"https://example.com/":          true,
		"https://a.b.example.com/x?y=z": true,
		"HTTPS://EXAMPLE.COM/":          true,
		"http://allowed.test/":          true,
		"http://example.com/":           false,
		"https://example.org/":          false,
		"https://example.com.evil.test": false,
		"ftp://example.com/":            false,
		"about:blank":                   false,
		"":                              false,
	} {
		if got := GrantedSite(raw, sites); got != want {
			t.Errorf("GrantedSite(%q) = %v, want %v", raw, got, want)
		}
		f := RequestFacts{Method: "GET", URL: raw, TopLevel: true, TopLevelKnown: true, GrantedSites: sites}
		if want && Classify(f) != Allow {
			t.Errorf("Classify(%q) = %v for a granted site", raw, Classify(f))
		}
		if !want && Classify(f) == Allow {
			t.Errorf("Classify(%q) allowed a site GrantedSite refuses", raw)
		}
	}
}
