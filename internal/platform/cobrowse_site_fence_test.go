package platform

import (
	"errors"
	"strings"
	"testing"
)

const (
	approvedSite = "https://example.com"
	approvedURL  = "https://shop.example.com/form"
	otherURL     = "https://shop.example.net/form"
)

var scrollX, scrollY = 5.0, 5.0

// siteActions are the fenced actions, each with the forms that differ in what
// they send before the input.
var siteActions = []struct {
	name string
	run  func(m *CobrowseSessionManager, id, site string) error
}{
	{"type", func(m *CobrowseSessionManager, id, site string) error {
		_, err := m.TypeWith(id, "secret", TypeOptions{ExpectedSite: site})
		return err
	}},
	{"type replace", func(m *CobrowseSessionManager, id, site string) error {
		_, err := m.TypeWith(id, "secret", TypeOptions{Selector: "#i", Clear: true, ExpectedSite: site})
		return err
	}},
	{"type clear", func(m *CobrowseSessionManager, id, site string) error {
		_, err := m.TypeWith(id, "", TypeOptions{Selector: "#i", Clear: true, ExpectedSite: site})
		return err
	}},
	{"select", func(m *CobrowseSessionManager, id, site string) error {
		_, err := m.SelectOnSite(id, "", "#s", "v", "", site)
		return err
	}},
	{"key", func(m *CobrowseSessionManager, id, site string) error {
		_, err := m.KeyOnSite(id, "Enter", 0, site)
		return err
	}},
	{"scroll", func(m *CobrowseSessionManager, id, site string) error {
		_, err := m.ScrollOnSite(id, "", &scrollX, &scrollY, 0, 100, site)
		return err
	}},
}

// installSitePage makes the fake page answer every step of the four actions.
// urlAt gives the page URL for the nth frame tree read (from 1).
func installSitePage(f *fakeCDPServer, urlAt func(n int) string) (reads func() int) {
	n := 0
	f.mu.Lock()
	defer f.mu.Unlock()
	f.custom = func(method string, params map[string]any) (map[string]any, bool) {
		value := func(v any) (map[string]any, bool) {
			return map[string]any{"result": map[string]any{"type": "object", "value": v}}, true
		}
		switch method {
		case "Page.getFrameTree":
			f.mu.Lock()
			n++
			u := urlAt(n)
			f.mu.Unlock()
			return frameTreeResult([]fakeFrame{{ID: "R", URL: u, LoaderID: "L"}}), true
		case "Runtime.callFunctionOn":
			return value(map[string]any{"ok": true, "match": true, "empty": true})
		case "Runtime.evaluate":
			expr, _ := params["expression"].(string)
			switch {
			case strings.Contains(expr, "/*edit:focus*/"):
				return map[string]any{"result": map[string]any{"type": "object", "objectId": "o", "className": "HTMLInputElement"}}, true
			case strings.Contains(expr, "HTMLSelectElement"):
				return value(map[string]any{"value": "v", "label": "V"})
			case strings.Contains(expr, "scrollable"):
				return value(map[string]any{"x": 5, "y": 5, "top": 0, "left": 0, "scrollable": true})
			}
		}
		return nil, false
	}
	return func() int { f.mu.Lock(); defer f.mu.Unlock(); return n }
}

// inputs counts what reached the page as input, including the select script.
func inputs(f *fakeCDPServer) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		expr, _ := c.Params["expression"].(string)
		if strings.HasPrefix(c.Method, "Input.") || strings.Contains(expr, "HTMLSelectElement") {
			n++
		}
	}
	return n
}

func TestExpectedSiteFence(t *testing.T) {
	for _, a := range siteActions {
		for _, tc := range []struct {
			name, url, site string
			allowed         bool
		}{
			{"same site", approvedURL, approvedSite, true},
			{"same site, key without scheme", approvedURL, "example.com", true},
			{"fragment is ignored", approvedURL + "#a b", approvedSite, true},
			{"other site", otherURL, approvedSite, false},
			{"other scheme", "http://shop.example.com/form", approvedSite, false},
			{"page without a site", "about:blank", approvedSite, false},
			{"page URL missing", "", approvedSite, false},
			{"expected value that is no key", approvedURL, "https://shop.example.com", false},
		} {
			t.Run(a.name+"/"+tc.name, func(t *testing.T) {
				m, st, f := startSessionOnFakeCDP(t)
				installSitePage(f, func(int) string { return tc.url })
				err := a.run(m, st.ID, tc.site)
				if tc.allowed {
					if err != nil || inputs(f) == 0 {
						t.Fatalf("err = %v, %d inputs", err, inputs(f))
					}
					return
				}
				if err != ErrTargetChanged {
					t.Fatalf("err = %v, want ErrTargetChanged unchanged", err)
				}
				if n := inputs(f); n != 0 {
					t.Fatalf("%d inputs were sent", n)
				}
			})
		}
	}
}

// A page that leaves the site at any read before the input is refused, so the
// last read is one that counts. Which read that is differs per action; the loop
// finds it from an allowed run.
func TestExpectedSiteFenceCatchesARedirectAtEveryRead(t *testing.T) {
	for _, a := range siteActions {
		t.Run(a.name, func(t *testing.T) {
			m, st, f := startSessionOnFakeCDP(t)
			reads := installSitePage(f, func(int) string { return approvedURL })
			before := reads()
			if err := a.run(m, st.ID, approvedSite); err != nil {
				t.Fatal(err)
			}
			total := reads() - before
			if total == 0 {
				t.Fatal("the page was never read")
			}
			// The last read must be a site check with nothing but the element
			// verify between it and the input.
			m, st, f = startSessionOnFakeCDP(t)
			reads = installSitePage(f, func(n int) string {
				if n >= total {
					return otherURL
				}
				return approvedURL
			})
			if err := a.run(m, st.ID, approvedSite); err != ErrTargetChanged {
				t.Fatalf("redirect at read %d of %d: err = %v", total, total, err)
			}
			if n := inputs(f); n != 0 || reads() != total {
				t.Fatalf("%d inputs after the redirect, %d reads", n, reads())
			}
		})
	}
}

// A human who takes control during the site read stops the input.
func TestExpectedSiteFenceHandoffDuringTheRead(t *testing.T) {
	for _, a := range siteActions {
		t.Run(a.name, func(t *testing.T) {
			m, st, f := startSessionOnFakeCDP(t)
			s, err := m.sessionForAction(st.ID)
			if err != nil {
				t.Fatal(err)
			}
			installSitePage(f, func(int) string {
				s.mu.Lock()
				s.explicitHandoff = true
				s.mu.Unlock()
				return approvedURL
			})
			if err := a.run(m, st.ID, approvedSite); !errors.Is(err, ErrHandedOff) {
				t.Fatalf("err = %v, want ErrHandedOff", err)
			}
			if n := inputs(f); n != 0 {
				t.Fatalf("%d inputs after the handoff", n)
			}
		})
	}
}

func TestNoExpectedSiteIsNoFence(t *testing.T) {
	for _, a := range siteActions {
		t.Run(a.name, func(t *testing.T) {
			m, st, f := startSessionOnFakeCDP(t)
			installSitePage(f, func(int) string { return "about:blank" })
			if err := a.run(m, st.ID, ""); err != nil || inputs(f) == 0 {
				t.Fatalf("err = %v, %d inputs", err, inputs(f))
			}
		})
	}
}

func TestStatusReportsWriteSiteFence(t *testing.T) {
	s := &cobrowseSession{}
	for _, tracking := range []bool{false, true} {
		s.tracking = tracking
		if st, _ := s.statusBase(); st.WriteSiteFence != "expected_site_v1" {
			t.Fatalf("tracking %v: write_site_fence = %q", tracking, st.WriteSiteFence)
		}
	}
}
