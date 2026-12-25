package browserurl

import "testing"

// TestSiteKey pins the expected_site key rules. The platform computes the same
// keys, so a changed expectation here is a contract change on both sides.
func TestSiteKey(t *testing.T) {
	for raw, want := range map[string]string{
		// Scheme plus registrable domain.
		"https://example.com/":                "https://example.com",
		"http://example.com/":                 "http://example.com",
		"HTTPS://Shop.Example.CO.UK/cart?a=b": "https://example.co.uk",
		"https://example.com./":               "https://example.com",
		"https://example.com":                 "https://example.com",
		"https://example.com?next=http://b/":  "https://example.com",
		"https://example.com#@other.com":      "https://example.com",
		"https://example.com/100%":            "https://example.com",
		"https://bücher.example.com/":         "https://example.com",
		"https://www.bücher.de/":              "https://xn--bcher-kva.de",
		// Private suffixes separate tenants.
		"https://alice.github.io/edit": "https://alice.github.io",
		"https://bob.github.io/edit":   "https://bob.github.io",
		// Names below no listed suffix, and single labels, stay whole.
		"http://router/admin":          "http://router",
		"http://printer.local/admin":   "http://printer.local",
		"http://a.printer.local/admin": "http://a.printer.local",
		// Ports are not part of a site.
		"https://example.com:443/":  "https://example.com",
		"http://example.com:80/":    "http://example.com",
		"https://example.com:8443/": "https://example.com",
		"http://192.168.1.10:8080/": "http://192.168.1.10",
		"http://[fd00::1]:80/":      "http://[fd00::1]",
		// IP literals, in every browser spelling.
		"http://192.168.1.10/":           "http://192.168.1.10",
		"http://0300.0250.01.012/":       "http://192.168.1.10",
		"http://0xc0a8010a/":             "http://192.168.1.10",
		"http://3232235786/":             "http://192.168.1.10",
		"http://192.168.1.10./":          "http://192.168.1.10",
		"http://[::ffff:192.168.1.10]/":  "http://192.168.1.10",
		"http://[::ffff:c0a8:10a]/":      "http://192.168.1.10",
		"https://[::ffff:8.8.8.8]/":      "https://8.8.8.8",
		"http://[FD00:0:0:0:0:0:0:1]/":   "http://[fd00::1]",
		"https://[2001:db8:0:0:1::1]/":   "https://[2001:db8::1:0:0:1]",
		"https://10.0.0.1.example.com/x": "https://example.com",
		// No key.
		"":                                    "",
		"example.com":                         "",
		"about:blank":                         "",
		"data:text/html,hi":                   "",
		"file:///tmp/page":                    "",
		"chrome-error://chromewebdata/":       "",
		"blob:https://example.com/id":         "",
		"https://":                            "",
		"https:///example.com":                "",
		"https://co.uk/":                      "",
		"https://github.io/":                  "",
		"https://a..example.com/":             "",
		"http://1.2.3.4.5/":                   "",
		"http://256.1.1.1/":                   "",
		"https://user@example.com/":           "",
		"https://user:pw@example.com/":        "",
		"https://evil.example\\@example.com/": "",
		"https://example.com/with space":      "",
		"\thttps://example.com/":              "",
		"https://example.com/\x00":            "",
		"https://example.com/\x7f":            "",
		"https://example.com:port/":           "",
	} {
		got, ok := SiteKey(raw)
		if got != want || ok != (want != "") {
			t.Errorf("SiteKey(%q) = %q, %v, want %q", raw, got, ok, want)
		}
		if ok && !ValidExpectedSite(got) {
			t.Errorf("SiteKey(%q) = %q is not stable", raw, got)
		}
	}
}

func TestValidExpectedSiteAcceptsOnlyTheCanonicalForm(t *testing.T) {
	for _, s := range []string{
		"https://example.com", "http://192.168.1.10", "http://[fd00::1]", "http://router",
		"example.com", "192.168.1.10", "[fd00::1]", "router", "alice.github.io",
	} {
		if !ValidExpectedSite(s) {
			t.Errorf("ValidExpectedSite(%q) = false", s)
		}
	}
	for _, s := range []string{
		"", " ", "https://", "https://example.com/", "https://www.example.com", "HTTPS://example.com",
		"https://example.com:443", "https://example.com:8443", "http://[::ffff:192.168.1.10]", "https://co.uk",
		"www.example.com", "Example.com", "example.com:443", "example.com/", "co.uk", "fd00::1", "ftp://example.com",
	} {
		if ValidExpectedSite(s) {
			t.Errorf("ValidExpectedSite(%q) = true", s)
		}
	}
}

func TestOnSite(t *testing.T) {
	for _, tc := range []struct {
		page, expected string
		want           bool
	}{
		{"https://shop.example.com/a", "https://example.com", true},
		{"https://shop.example.com/a", "example.com", true},
		{"http://shop.example.com/a", "example.com", true},
		{"http://shop.example.com/a", "https://example.com", false},
		{"https://example.net/", "https://example.com", false},
		{"https://example.net/", "example.com", false},
		{"https://example.com.evil.net/", "example.com", false},
		{"https://bob.github.io/", "alice.github.io", false},
		{"http://[::ffff:192.168.1.10]/", "192.168.1.10", true},
		{"http://[fd00::1]:8080/", "[fd00::1]", true},
		{"about:blank", "example.com", false},
		{"about:blank", "", false},
		{"", "", false},
		// An expected value that is not a key matches nothing, not even itself.
		{"https://co.uk/", "co.uk", false},
		{"https://www.example.com/", "https://www.example.com", false},
	} {
		if got := OnSite(tc.page, tc.expected); got != tc.want {
			t.Errorf("OnSite(%q, %q) = %v, want %v", tc.page, tc.expected, got, tc.want)
		}
	}
}
