package modelpin

import "testing"

func TestRequestedIsStrict(t *testing.T) {
	cases := []struct {
		body string
		want string
		ok   bool
	}{
		{`{"model":"m","x":1}`, "m", true},
		{` {"x":{"model":"inner"},"model":"m"} `, "m", true},
		{`{"x":1}`, "", false},
		{`{"model":"a","model":"b"}`, "", false},
		{`{"model":"a","MODEL":"a"}`, "", false},
		{`{"Model":"a"}`, "", false},
		{`{"model":1}`, "", false},
		{`{"model":null}`, "", false},
		{`["model"]`, "", false},
		{`{"model":"a"}{"model":"b"}`, "", false},
		{`{"model":"a"} x`, "", false},
		{`{"model":"a"`, "", false},
		{``, "", false},
	}
	for _, c := range cases {
		got, ok := Requested([]byte(c.body))
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%q = %q,%v want %q,%v", c.body, got, ok, c.want, c.ok)
		}
	}
}
