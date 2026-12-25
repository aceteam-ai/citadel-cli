//go:build linux

package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
)

// TestCobrowseRealBrowserLocalModePipe is #1584's acceptance on Linux: a local
// mode session without a saved profile opens no listening TCP
// port, and actions, popup tracking and screenshots still work over the pipe.
func TestCobrowseRealBrowserLocalModePipe(t *testing.T) {
	e := newRealEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/popup" {
			fmt.Fprint(w, `<!doctype html><title>popup</title><p>popup page</p>`)
			return
		}
		fmt.Fprint(w, `<!doctype html><title>main</title><button id="pop" onclick="window.open('/popup','_blank')">popup</button>`)
	}))
	defer srv.Close()

	m := e.manager()
	m.EnableLocalMode()
	m.EnableTargetTracking(nil, nil)
	st := startReal(t, m, srv.URL+"/")
	if !cdppipe.IsHandle(st.DebugPort) {
		t.Fatalf("local mode session runs on TCP port %d", st.DebugPort)
	}

	listening := listeningInodes(t)
	procs := procsMentioning(st.Profile)
	if len(procs) == 0 {
		t.Fatal("found no browser process to inspect")
	}
	for _, pid := range procs {
		for _, target := range fdTargets(pid) {
			if addr, ok := listening[target]; ok {
				t.Errorf("browser process %d listens on TCP %s", pid, decodeProcAddr(addr))
			}
		}
	}

	if _, err := m.Click(st.ID, "#pop", nil, nil); err != nil {
		t.Fatalf("click: %v", err)
	}
	var got CobrowseTargets
	if !waitUntilReal(20*time.Second, func() bool {
		var err error
		got, err = m.Targets(st.ID)
		return err == nil && len(got.Targets) == 2
	}) {
		t.Fatalf("popup not tracked over the pipe: %+v", got)
	}
	if shot, err := m.Screenshot(st.ID); err != nil || len(shot) < 100 {
		t.Fatalf("screenshot: %d bytes, %v", len(shot), err)
	}
}
