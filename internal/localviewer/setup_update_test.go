package localviewer

import (
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestSetupUpdatePreferenceRoutes(t *testing.T) {
	enabled, writes := true, 0
	workerEnabled, workerWrites := true, 0
	srv := New(Config{TokenDir: t.TempDir(), Setup: &SetupConfig{
		UpdateState:       func() SetupUpdateState { return SetupUpdateState{Available: true, Enabled: enabled} },
		DisableAutoUpdate: func() (SetupActionResult, error) { writes++; enabled = false; return SetupActionResult{OK: true}, nil },
		WorkerUpdateState: func() SetupUpdateState { return SetupUpdateState{Available: true, Enabled: workerEnabled} },
		DisableWorkerAutoUpdate: func() (SetupActionResult, error) {
			workerWrites++
			workerEnabled = false
			return SetupActionResult{OK: true}, nil
		},
	}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	base := "http://127.0.0.1:" + strconv.Itoa(srv.Port())
	request := func(method, path, body string, hdr map[string]string, cookie bool) *http.Response {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		if cookie {
			req.AddCookie(&http.Cookie{Name: srv.cookieName(), Value: srv.cookie})
		}
		resp, err := (&http.Client{CheckRedirect: noRedirect}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	good := map[string]string{"Origin": base, csrfHeader: srv.bearer, "Content-Type": "application/json"}
	for _, tc := range []struct {
		name   string
		hdr    map[string]string
		cookie bool
		status int
	}{
		{"no cookie", good, false, http.StatusForbidden},
		{"no token", map[string]string{"Origin": base}, true, http.StatusForbidden},
		{"foreign origin", map[string]string{"Origin": "http://example.test", csrfHeader: srv.bearer}, true, http.StatusForbidden},
		{"no confirmation", good, true, http.StatusBadRequest},
	} {
		if r := request("POST", "/api/setup/update/disable", "{}", tc.hdr, tc.cookie); r.StatusCode != tc.status {
			t.Fatalf("%s: %d", tc.name, r.StatusCode)
		}
		if r := request("POST", "/api/setup/update/worker/disable", "{}", tc.hdr, tc.cookie); r.StatusCode != tc.status {
			t.Fatalf("worker %s: %d", tc.name, r.StatusCode)
		}
	}
	if writes != 0 || workerWrites != 0 {
		t.Fatal("refused request wrote a preference")
	}
	// Read-only polling never sets a preference.
	for range 3 {
		r := request("GET", "/api/setup/state", "{}", good, true)
		var st setupState
		if err := json.NewDecoder(r.Body).Decode(&st); err != nil || st.AutoUpdate == nil || !st.AutoUpdate.Enabled || st.WorkerAutoUpdate == nil || !st.WorkerAutoUpdate.Enabled {
			t.Fatalf("state: %+v %v", st, err)
		}
	}
	if writes != 0 {
		t.Fatal("polling wrote a preference")
	}
	if r := request("POST", "/api/setup/update/disable", `{"confirm":true}`, good, true); r.StatusCode != http.StatusOK || enabled || writes != 1 {
		t.Fatalf("confirmed off: %d %t %d", r.StatusCode, enabled, writes)
	}
	if r := request("POST", "/api/setup/update/worker/disable", `{"confirm":true}`, good, true); r.StatusCode != http.StatusOK || workerEnabled || workerWrites != 1 {
		t.Fatalf("confirmed worker off: %d %t %d", r.StatusCode, workerEnabled, workerWrites)
	}
	for range 3 {
		r := request("GET", "/api/setup/state", "", good, true)
		var st setupState
		if err := json.NewDecoder(r.Body).Decode(&st); err != nil || st.AutoUpdate == nil || st.AutoUpdate.Enabled || st.WorkerAutoUpdate == nil || st.WorkerAutoUpdate.Enabled {
			t.Fatalf("off state: %+v %v", st, err)
		}
	}
	if writes != 1 || workerWrites != 1 {
		t.Fatal("page visits changed the off preference")
	}
}
