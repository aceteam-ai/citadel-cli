package cobrowsestream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func maskBrowserSession(t *testing.T, body string, onFrame func(screencastFrame)) (*cdpClient, func()) {
	t.Helper()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, body)
	}))
	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	st, err := m.StartSession(page.URL)
	if err != nil {
		page.Close()
		t.Fatal(err)
	}
	cdp, err := dialCDP(st.DebugPort, onFrame)
	if err != nil {
		_ = m.StopAll()
		page.Close()
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		res, probeErr := cdp.command(ctx, "Runtime.evaluate", map[string]any{
			"expression": "document.readyState === 'complete'", "returnByValue": true,
		})
		cancel()
		result, _ := res["result"].(map[string]any)
		if probeErr == nil && result["value"] == true {
			break
		}
		if time.Now().After(deadline) {
			cdp.Close()
			_ = m.StopAll()
			page.Close()
			t.Fatal("fixture document did not load")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cdp, func() { cdp.Close(); _ = m.StopAll(); page.Close() }
}

// A real browser proves the main-world hook reaches late open and closed
// roots, and that an unannotated code field and a type change are masked
// before the screencast can emit a frame.
func TestCaptureMaskLateFieldsInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	frames := make(chan screencastFrame, 4)
	cdp, done := maskBrowserSession(t, `<!doctype html><input id="code" value="123456"><input id="switch" type="hidden" value="654321">`,
		func(frame screencastFrame) {
			select {
			case frames <- frame:
			default:
			}
		})
	defer done()
	if err := cdp.startScreencast(60, 800, 600, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	expression := `(() => {
      const open = document.createElement('div'); document.body.append(open);
      const openRoot = open.attachShadow({mode:'open'});
      openRoot.innerHTML = '<input id="late" value="112233">';
      const closed = document.createElement('div'); document.body.append(closed);
      const closedRoot = closed.attachShadow({mode:'closed'});
      closedRoot.innerHTML = '<input id="late-closed" value="445566">';
      document.querySelector('#switch').type = 'text';
      return new Promise(resolve => requestAnimationFrame(() => resolve(JSON.stringify([
        document.querySelector('#code'), document.querySelector('#switch'),
        openRoot.querySelector('#late'), closedRoot.querySelector('#late-closed')
      ].map(x => getComputedStyle(x).webkitTextFillColor)))));
    })()`
	res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{"expression": expression, "awaitPromise": true, "returnByValue": true})
	if err != nil {
		t.Fatal(err)
	}
	inner, _ := res["result"].(map[string]any)
	value, _ := inner["value"].(string)
	var colors []string
	if err := json.Unmarshal([]byte(value), &colors); err != nil || len(colors) != 4 {
		t.Fatalf("mask styles unavailable: %q, %v; CDP result: %v", value, err, res)
	}
	for _, color := range colors {
		if color != "rgba(0, 0, 0, 0)" {
			t.Fatalf("captured input was visible: %v", colors)
		}
	}
	// Discard startup frames, then cause another paint after the style check.
	for {
		select {
		case <-frames:
		default:
			goto drained
		}
	}
drained:
	if _, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{"expression": `document.body.style.border = '3px solid blue'`}); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-frames:
		if len(frame.jpeg) == 0 {
			t.Fatal("empty screencast frame")
		}
	case <-ctx.Done():
		t.Fatal("screencast did not emit a frame")
	}
}

func TestCaptureMaskRefusesExistingClosedRootInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	cdp, done := maskBrowserSession(t, `<!doctype html><body><script>const host=document.createElement('div'); document.body.append(host); host.attachShadow({mode:'closed'}).innerHTML='<input value="123456">';</script>`, nil)
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := cdp.captureFirstFrame(ctx, 60); err == nil {
		t.Fatal("existing closed root was captured")
	}
}

func TestCaptureMaskRescansWhenPageSetsInstallMarkerInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	cdp, done := maskBrowserSession(t, `<!doctype html><body><script>Object.defineProperty(window, '__citadelCaptureMaskInstalled', {value: true})</script><input id="code" value="SYNTHETIC-CODE">`, nil)
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	assertColor := func(want string) {
		t.Helper()
		res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
			"expression":    `getComputedStyle(document.querySelector('#code')).webkitTextFillColor`,
			"returnByValue": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		result, _ := res["result"].(map[string]any)
		if got, _ := result["value"].(string); got != want {
			t.Fatalf("input color = %q, want %q", got, want)
		}
	}
	if _, err := cdp.captureFirstFrame(ctx, 60); err != nil {
		t.Fatal(err)
	}
	assertColor("rgba(0, 0, 0, 0)")
	if _, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"expression": `document.querySelector('#code').style.setProperty('-webkit-text-fill-color', 'rgb(255, 0, 0)', 'important')`,
	}); err != nil {
		t.Fatal(err)
	}
	assertColor("rgb(255, 0, 0)")
	if _, err := cdp.captureFirstFrame(ctx, 60); err != nil {
		t.Fatal(err)
	}
	assertColor("rgba(0, 0, 0, 0)")
}
