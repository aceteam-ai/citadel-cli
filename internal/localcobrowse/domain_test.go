package localcobrowse

import "testing"

func TestNonWebDomain(t *testing.T) {
	cases := []struct {
		domain string
		want   bool
	}{
		{"about:blank", true},
		{UnknownDomain, true},
		{"fe80::1", false},
		{"fd00::1", false},
		{"::1", false},
		{"2001:db8::1", false},
		{"localhost", false},
		{"a.test", false},
	}
	for _, c := range cases {
		if got := nonWebDomain(c.domain); got != c.want {
			t.Errorf("nonWebDomain(%q) = %v, want %v", c.domain, got, c.want)
		}
	}
}
