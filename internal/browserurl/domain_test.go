package browserurl

import "testing"

func TestRegistrableDomainForEffectGrant(t *testing.T) {
	cases := map[string]string{
		"https://shop.example.com/order": "example.com",
		"https://www.example.com/":       "example.com",
		"https://a.github.io/":           "a.github.io",
		"https://b.github.io/":           "b.github.io",
		"http://0x7f000001/":             "127.0.0.1",
		"data:text/html,hello":           UnknownDomain,
		"http://1.2.3.4.5/":              UnknownDomain,
	}
	for raw, want := range cases {
		if got := RegistrableDomain(raw); got != want {
			t.Errorf("RegistrableDomain(%q) = %q, want %q", raw, got, want)
		}
	}
}
