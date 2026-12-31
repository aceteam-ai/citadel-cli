//go:build linux

package platform

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
)

// listeningInodes maps the socket inode of every listening TCP socket.
func listeningInodes(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n")[1:] {
			if c := strings.Fields(line); len(c) > 9 && c[3] == "0A" {
				out["socket:["+c[9]+"]"] = c[1]
			}
		}
	}
	return out
}

func fdTargets(pid int) map[string]string {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	ents, _ := os.ReadDir(dir)
	out := map[string]string{}
	for _, e := range ents {
		if l, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil {
			out[e.Name()] = l
		}
	}
	return out
}

// TestCobrowseRealBrowserProfilePipe is #2597's pipe acceptance: a saved
// profile session listens on no TCP port, no helper process holds the
// automation pipe, and every co-browse action still works.
func TestCobrowseRealBrowserProfilePipe(t *testing.T) {
	e := newRealEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/two" {
			fmt.Fprint(w, `<!doctype html><title>two</title><h1 id="h">second page</h1>`)
			return
		}
		fmt.Fprint(w, `<!doctype html><title>one</title><input id="i"><button id="b" onclick="document.title='clicked'">go</button><div style="height:4000px"></div>`)
	}))
	defer srv.Close()

	m := e.manager()
	p := &fakeProfile{}
	st, err := m.StartSessionWithProfile(srv.URL+"/", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	if !cdppipe.IsHandle(st.DebugPort) {
		t.Fatalf("saved profile runs on TCP port %d", st.DebugPort)
	}

	m.mu.Lock()
	browserPID := m.sessions[st.ID].proc.browserPID
	m.mu.Unlock()
	pipe := fdTargets(browserPID)
	if !strings.HasPrefix(pipe["3"], "socket:") || !strings.HasPrefix(pipe["4"], "socket:") {
		t.Fatalf("browser descriptors 3 and 4 are %q and %q", pipe["3"], pipe["4"])
	}
	listening := listeningInodes(t)
	procs := procsMentioning(st.Profile)
	if len(procs) == 0 {
		t.Fatal("found no browser process to inspect")
	}
	for _, pid := range procs {
		for fd, target := range fdTargets(pid) {
			if addr, ok := listening[target]; ok {
				t.Errorf("browser process %d listens on TCP %s", pid, decodeProcAddr(addr))
			}
			if pid != browserPID && (target == pipe["3"] || target == pipe["4"]) {
				t.Errorf("helper process %d inherited the automation pipe on fd %s", pid, fd)
			}
		}
	}

	step := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	_, err = m.Click(st.ID, "#i", nil, nil)
	step("click", err)
	_, err = m.Type(st.ID, "typed text")
	step("type", err)
	res, err := m.PageState(st.ID)
	step("page state", err)
	if res.URL != srv.URL+"/" {
		t.Fatalf("page state = %+v", res)
	}
	v, err := cdpCommand(st.DebugPort, "Runtime.evaluate", map[string]any{"expression": `document.querySelector("#i").value`, "returnByValue": true})
	step("evaluate", err)
	if got := v["result"].(map[string]any)["value"]; got != "typed text" {
		t.Fatalf("typed value = %v", got)
	}
	_, err = m.Key(st.ID, "Tab")
	step("key", err)
	_, err = m.Scroll(st.ID, "#b", nil, nil, 0, 200)
	step("scroll", err)
	_, err = m.Click(st.ID, "#b", nil, nil)
	step("click button", err)
	if shot, err := m.Screenshot(st.ID); err != nil || len(shot) < 100 {
		t.Fatalf("screenshot: %d bytes, %v", len(shot), err)
	}
	_, err = m.Handoff(st.ID)
	step("handoff", err)
	if _, err := m.Navigate(st.ID, srv.URL+"/two"); err == nil {
		t.Fatal("agent navigated during a handoff")
	}
	_, err = m.Resume(st.ID)
	step("resume", err)
	_, err = m.Navigate(st.ID, srv.URL+"/two")
	step("navigate", err)
	text, err := m.Extract(st.ID, "#h", nil)
	step("extract", err)
	if text.Text != "second page" {
		t.Fatalf("extract = %+v", text)
	}

	// The browser closes itself on request (so logins are flushed) and the
	// profile is sealed.
	start := time.Now()
	step("stop", m.Stop(st.ID))
	if took := time.Since(start); took >= gracefulCloseWait {
		t.Errorf("graceful close did not work over the pipe: stop took %s", took)
	}
	if _, persisted, _ := p.counts(); persisted != 1 {
		t.Fatalf("persisted %d times", persisted)
	}
}

// TestCobrowseRealBrowserProfilePipeEndsWithTheNode proves a browser does not
// outlive the node's end of the pipe with an unlocked profile open.
func TestCobrowseRealBrowserProfilePipeEndsWithTheNode(t *testing.T) {
	e := newRealEnv(t)
	m := e.manager()
	st, err := m.StartSessionWithProfile("", &fakeProfile{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	m.mu.Lock()
	proc := m.sessions[st.ID].proc
	m.mu.Unlock()
	// An oversized or malformed message, a dead node or a closed broker all
	// look the same to the browser: its pipe ends.
	proc.closePipe()
	select {
	case <-proc.exited:
	case <-time.After(20 * time.Second):
		t.Fatal("browser kept running without its automation pipe")
	}
}

func decodeProcAddr(s string) string {
	host, port, _ := strings.Cut(s, ":")
	raw, err := hex.DecodeString(host)
	if err != nil || len(raw) != net.IPv4len {
		return s
	}
	return fmt.Sprintf("%d.%d.%d.%d:0x%s", raw[3], raw[2], raw[1], raw[0], port)
}
