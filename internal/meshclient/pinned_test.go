package meshclient

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// recorder is a stand-in for the forwarding Handler.
type recorder struct {
	hits   int
	target string
	body   string
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.hits++
	r.target = req.Header.Get(TargetHeader)
	b, _ := io.ReadAll(req.Body)
	r.body = string(b)
	w.WriteHeader(http.StatusOK)
}

func pinnedDo(h http.Handler, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPinnedTargetCannotBeOverriddenByTheRequest(t *testing.T) {
	next := &recorder{}
	h := NewPinnedHandler(next, "lane-peer", "")
	// A request naming another peer, in any casing, still goes to the lane's peer.
	rec := pinnedDo(h, `{"model":"m"}`, map[string]string{TargetHeader: "someone-else", "x-citadel-mesh-target": "again"})
	if rec.Code != 200 || next.target != "lane-peer" {
		t.Fatalf("code %d, target seen by the forwarder %q", rec.Code, next.target)
	}
	// And with no header at all.
	if pinnedDo(h, `{"model":"m"}`, nil); next.target != "lane-peer" {
		t.Fatalf("target %q", next.target)
	}
}

func TestPinnedModelRefusesAnythingButTheModel(t *testing.T) {
	for name, body := range map[string]string{
		"other model":   `{"model":"other","messages":[]}`,
		"no model":      `{"messages":[]}`,
		"empty model":   `{"model":""}`,
		"non-string":    `{"model":["m"]}`,
		"null":          `{"model":null}`,
		"duplicate key": `{"model":"m","model":"other"}`,
		"case variant":  `{"model":"m","Model":"other"}`,
		"not an object": `["m"]`,
		"garbage":       `{"model":`,
		"prefix":        `{"model":"m2"}`,
		"second object": `{"model":"m"}{"model":"other"}`,
		"trailing junk": `{"model":"m"} junk`,
		"trailing json": `{"model":"m"} []`,
		"last wins":     `{"model":"other","model":"m"}`,
		"sole variant":  `{"Model":"m"}`,
		"upper variant": `{"MODEL":"m"}`,
	} {
		next := &recorder{}
		rec := pinnedDo(NewPinnedHandler(next, "p", "m"), body, nil)
		if rec.Code != http.StatusForbidden || next.hits != 0 {
			t.Errorf("%s: code %d, forwarder hits %d; want a refusal before anything is forwarded", name, rec.Code, next.hits)
		}
	}
}

func TestPinnedModelForwardsTheBodyVerbatim(t *testing.T) {
	next := &recorder{}
	const body = `{"messages":[{"role":"user","content":"hi"}],"model":"m","stream":true}`
	if rec := pinnedDo(NewPinnedHandler(next, "p", "m"), body, nil); rec.Code != 200 || next.body != body {
		t.Fatalf("code %d body %q", rec.Code, next.body)
	}
}

func TestUnpinnedModelDoesNotInspectTheBody(t *testing.T) {
	next := &recorder{}
	if rec := pinnedDo(NewPinnedHandler(next, "p", ""), `not json`, nil); rec.Code != 200 || next.body != "not json" {
		t.Fatalf("code %d body %q", rec.Code, next.body)
	}
}

func TestPinnedModelAllowsOnlyWhitespaceAfterTheObject(t *testing.T) {
	next := &recorder{}
	h := NewPinnedHandler(next, "p", "m")
	if rec := pinnedDo(h, "{\"model\":\"m\"} \n\t", nil); rec.Code != 200 {
		t.Fatalf("trailing whitespace must be accepted: %d", rec.Code)
	}
}
