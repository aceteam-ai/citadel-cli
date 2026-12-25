package platform_test

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

var fencedPayloads = map[string]map[string]string{
	"type":   {"text": "secret"},
	"select": {"selector": "select", "value": "v"},
	"key":    {"key": "Enter"},
	"scroll": {"x": "1", "y": "1", "dx": "0", "dy": "2"},
}

func withField(p map[string]string, kv ...string) map[string]string {
	out := maps.Clone(p)
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func inputCalls(f *platform.DispatchFixture, page string) int {
	n := 0
	for _, call := range f.Calls(page) {
		if strings.HasPrefix(call, "Input.") {
			n++
		}
	}
	return n
}

// The site is read from the page the action is aimed at. The opener stays on
// app.test while the popup, the active page, is on login.test.
func TestExpectedSiteIsCheckedOnTheTargetTab(t *testing.T) {
	for action, fields := range fencedPayloads {
		t.Run(action, func(t *testing.T) {
			f, h, id := startDispatch(t, true)
			f.Set([2]string{"a", "https://app.test/"}, [2]string{"p", "https://login.test/"})
			_, err := dispatch(t, h, action, id, withField(fields, "target_id", "p", "expected_site", "https://app.test"))
			if !errors.Is(err, platform.ErrTargetChanged) {
				t.Fatalf("the opener's site passed for the popup: %v", err)
			}
			if a, p := inputCalls(f, "a"), inputCalls(f, "p"); a+p != 0 {
				t.Fatalf("input sent: %d to the opener, %d to the popup", a, p)
			}
			for _, site := range []string{"https://login.test", "login.test"} {
				if _, err := dispatch(t, h, action, id, withField(fields, "target_id", "p", "expected_site", site)); err != nil {
					t.Fatalf("%s: %v", site, err)
				}
			}
			if n := inputCalls(f, "a"); n != 0 {
				t.Fatalf("%d inputs reached the opener", n)
			}
			if n := inputCalls(f, "p"); n == 0 && action != "select" {
				t.Fatal("no input reached the popup")
			}
		})
	}
}

func TestExpectedSitePayloadIsNeverSilentlyIgnored(t *testing.T) {
	f, h, id := startDispatch(t, false)
	for action, fields := range fencedPayloads {
		for _, site := range []string{"", "https://app.test/", "https://app.test:443", "not a site"} {
			if _, err := dispatch(t, h, action, id, withField(fields, "expected_site", site)); !errors.Is(err, platform.ErrExpectedSiteInvalid) {
				t.Errorf("%s with expected_site %q: %v", action, site, err)
			}
		}
	}
	for action, fields := range map[string]map[string]string{
		"click":          {"selector": "button"},
		"fill":           {"fields": "[]"},
		"navigate":       {"url": "https://app.test/"},
		"set_file_input": {"selector": "input", "staged_name": "a", "expected_url": "https://app.test/"},
	} {
		_, err := dispatch(t, h, action, id, withField(fields, "expected_site", "https://app.test"))
		if err == nil || !strings.Contains(err.Error(), "expected_site is not supported") {
			t.Errorf("%s: %v", action, err)
		}
	}
	if n := inputCalls(f, "a"); n != 0 {
		t.Fatalf("%d inputs were sent", n)
	}
	out, err := dispatch(t, h, "status", id, nil)
	if err != nil || out["write_site_fence"] != "expected_site_v1" {
		t.Fatalf("status write_site_fence = %v, %v", out["write_site_fence"], err)
	}
}
