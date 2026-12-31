package cobrowsestream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func maskBrowserSession(t *testing.T, body string, onFrame func(screencastFrame)) (*cdpClient, func()) {
	cdp, done, _ := maskBrowserSessionWithPort(t, body, onFrame)
	return cdp, done
}

func maskBrowserSessionWithPort(t *testing.T, body string, onFrame func(screencastFrame)) (*cdpClient, func(), int) {
	t.Helper()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/synthetic-object" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<!doctype html><input type="password" value="synthetic">`)
			return
		}
		if r.URL.Path == "/synthetic.pdf" {
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 100 100]>>endobj\ntrailer<</Root 1 0 R>>\n%%EOF"))
			return
		}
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
	return cdp, func() { cdp.Close(); _ = m.StopAll(); page.Close() }, st.DebugPort
}

func TestCaptureMaskObserversDoNotAccumulateAcrossConnectionsInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	first, done, port := maskBrowserSessionWithPort(t, `<!doctype html><input type="password" value="synthetic">`, nil)
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := first.captureFirstFrame(ctx, 60); err != nil {
		t.Fatal(err)
	}
	if got := captureMaskObserverCount(t, ctx, first); got != 1 {
		t.Fatalf("first connection observers = %d", got)
	}
	second, err := dialCDP(port, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := second.captureFirstFrame(ctx, 60); err != nil {
		t.Fatal(err)
	}
	if got := captureMaskObserverCount(t, ctx, second); got != 1 {
		t.Fatalf("second connection observers = %d", got)
	}
	first.Close()
	if got := captureMaskObserverCount(t, ctx, second); got != 1 {
		t.Fatalf("closing the first connection disabled the second: %d observers", got)
	}
	probe, err := dialCDP(port, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	frameTree, err := probe.command(ctx, "Page.getFrameTree", nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := frameTree["frameTree"].(map[string]any)
	frame, _ := tree["frame"].(map[string]any)
	world, err := probe.command(ctx, "Page.createIsolatedWorld", map[string]any{
		"frameId": frame["id"], "worldName": first.maskGuard.WorldName(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := probe.command(ctx, "Runtime.evaluate", map[string]any{
		"contextId": world["executionContextId"], "returnByValue": true,
		"expression": `(() => { const key=Object.getOwnPropertyNames(window).find(k=>k.startsWith('__citadelCaptureMaskInstalled_')); return key ? window[key].observedCount() : 0; })()`,
	})
	if err != nil {
		t.Fatal(err)
	}
	value, _ := res["result"].(map[string]any)
	if value["value"] != float64(0) {
		t.Fatalf("closed connection retained mask observers: %v", value)
	}
}

func TestCaptureMaskCamelCaseCodesInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	cdp, done := maskBrowserSession(t, `<!doctype html><body>
		<input name="otpCode" value="synthetic">
		<input id="mfaCode" value="synthetic">
		<input name="totpPin" value="synthetic">
		<input name="ordinaryText" value="visible">`, nil)
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := cdp.captureFirstFrame(ctx, 60); err != nil {
		t.Fatal(err)
	}
	res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"expression":    `Array.from(document.querySelectorAll('input')).map(f => getComputedStyle(f).webkitTextFillColor)`,
		"returnByValue": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	value, _ := res["result"].(map[string]any)
	colors, _ := value["value"].([]any)
	if len(colors) != 4 || colors[0] != "rgba(0, 0, 0, 0)" || colors[1] != "rgba(0, 0, 0, 0)" || colors[2] != "rgba(0, 0, 0, 0)" || colors[3] == "rgba(0, 0, 0, 0)" {
		t.Fatalf("camelCase code masking or ordinary text visibility failed: %v", colors)
	}
}

func TestCaptureMaskAllowsTopLevelPDFInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 100 100]>>endobj\ntrailer<</Root 1 0 R>>\n%%EOF"))
	}))
	defer page.Close()
	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	st, err := m.StartSession(page.URL + "/synthetic.pdf")
	if err != nil {
		t.Fatal(err)
	}
	defer m.StopAll()
	cdp, err := dialCDP(st.DebugPort, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cdp.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		res, probeErr := cdp.command(ctx, "Runtime.evaluate", map[string]any{
			"expression": "document.readyState === 'complete'", "returnByValue": true,
		})
		result, _ := res["result"].(map[string]any)
		if probeErr == nil && result["value"] == true {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("PDF fixture did not load")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := cdp.captureFirstFrame(ctx, 60); err != nil {
		t.Fatalf("top-level PDF refused still capture: %v", err)
	}
}

func TestCaptureMaskAllowsSameOriginObjectAndPDFEmbedInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	cdp, done := maskBrowserSession(t, `<!doctype html><body><object data="/synthetic-object" type="text/html"></object>`, nil)
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
			"expression":    "!!document.querySelector('object').contentDocument?.querySelector('input')",
			"returnByValue": true,
		})
		inner, _ := res["result"].(map[string]any)
		if err == nil && inner["value"] == true {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("same-origin object document did not load")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Start the PDF only after the object is ready so the two load clocks
	// cannot accidentally collapse into one on a fast test host.
	if _, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"expression": `(() => { const embed = document.createElement('embed'); embed.src = '/synthetic.pdf'; embed.type = 'application/pdf'; document.body.append(embed); })()`,
	}); err != nil {
		t.Fatal(err)
	}
	// The object input and PDF plugin have separate load clocks. Wait for the
	// PDF document's isolated world before asserting that a still is allowed.
	waitForEmbeddedPDFReady(t, ctx, cdp)
	if _, err := cdp.captureFirstFrame(ctx, 60); err != nil {
		frameTree, frameErr := cdp.command(ctx, "Page.getFrameTree", nil)
		t.Fatalf("embedded document refused still capture: %v; frame tree: %v (%v)", err, frameTree, frameErr)
	}
	if err := cdp.startScreencast(60, 800, 600, 1); err != nil {
		t.Fatalf("embedded document refused viewer stream: %v", err)
	}
	select {
	case <-cdp.Done():
		t.Fatal("embedded document ended the viewer")
	case <-time.After(100 * time.Millisecond):
	}
	res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"expression":    `(() => { const doc=document.querySelector('object').contentDocument; return doc && getComputedStyle(doc.querySelector('input')).webkitTextFillColor; })()`,
		"returnByValue": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	inner, _ := res["result"].(map[string]any)
	if inner["value"] != "rgba(0, 0, 0, 0)" {
		t.Fatalf("same-origin object input was not masked: %v", inner)
	}
}

func waitForEmbeddedPDFReady(t *testing.T, ctx context.Context, cdp *cdpClient) {
	t.Helper()
	if _, err := cdp.command(ctx, "Page.enable", nil); err != nil {
		t.Fatal(err)
	}
	for {
		before, err := cdp.command(ctx, "Page.getFrameTree", nil)
		if err == nil {
			id, loader := embeddedPDFFrame(before)
			if id != "" {
				world, err := cdp.command(ctx, "Page.createIsolatedWorld", map[string]any{
					"frameId": id, "worldName": "pdf-readiness-probe",
				})
				if err == nil && world["executionContextId"] != nil {
					result, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
						"contextId":  world["executionContextId"],
						"expression": "document.readyState === 'complete'", "returnByValue": true,
					})
					value, _ := result["result"].(map[string]any)
					if err == nil && value["value"] == true {
						after, err := cdp.command(ctx, "Page.getFrameTree", nil)
						if nextID, nextLoader := embeddedPDFFrame(after); err == nil && nextID == id && nextLoader == loader {
							return
						}
					}
				}
			}
		}
		if ctx.Err() != nil {
			t.Fatal("PDF embed frame did not become ready")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func embeddedPDFFrame(response map[string]any) (string, string) {
	tree, _ := response["frameTree"].(map[string]any)
	children, _ := tree["childFrames"].([]any)
	for _, child := range children {
		row, _ := child.(map[string]any)
		frame, _ := row["frame"].(map[string]any)
		url, _ := frame["url"].(string)
		id, _ := frame["id"].(string)
		loader, _ := frame["loaderId"].(string)
		if frame["mimeType"] == "application/pdf" && strings.HasSuffix(url, "/synthetic.pdf") && id != "" && loader != "" {
			return id, loader
		}
	}
	return "", ""
}

func captureMaskObserverCount(t *testing.T, ctx context.Context, cdp *cdpClient) int {
	t.Helper()
	frameTree, err := cdp.command(ctx, "Page.getFrameTree", nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := frameTree["frameTree"].(map[string]any)
	frame, _ := tree["frame"].(map[string]any)
	world, err := cdp.command(ctx, "Page.createIsolatedWorld", map[string]any{
		"frameId": frame["id"], "worldName": cdp.maskGuard.WorldName(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"contextId": world["executionContextId"], "returnByValue": true,
		"expression": `(() => {
          const key = Object.getOwnPropertyNames(window).find(k => k.startsWith('__citadelCaptureMaskInstalled_'));
          return key ? window[key].observedCount() : -1;
        })()`,
	})
	if err != nil {
		t.Fatal(err)
	}
	value, _ := res["result"].(map[string]any)
	count, _ := value["value"].(float64)
	if count < 1 {
		t.Fatalf("capture mask observer count unavailable: %v", value)
	}
	return int(count)
}

// A real browser proves an unannotated code field and a type change are
// masked before the screencast can emit a frame.
func TestCaptureMaskLateFieldsInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	frames := make(chan screencastFrame, 4)
	cdp, done := maskBrowserSession(t, `<!doctype html><input id="verification-code" value="123456"><input id="otp-switch" type="hidden" value="654321"><input id="ac" autocomplete="section-synthetic one-time-code" value="246810"><input id="cc" autocomplete="cc-number" value="synthetic"><input id="search" value="ordinary"><input id="postal_code" inputmode="numeric" maxlength="6" value="123456"><input id="promo_code" value="ordinary"><input id="code-button" type="button" value="ordinary">`,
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
	  const late = document.createElement('input'); late.name = 'otp'; late.value = '112233'; document.body.append(late);
	  document.querySelector('#otp-switch').type = 'text';
      return new Promise(resolve => requestAnimationFrame(() => resolve(JSON.stringify([
	    document.querySelector('#verification-code'), document.querySelector('#otp-switch'), document.querySelector('#ac'), document.querySelector('#cc'), late
      ].map(x => getComputedStyle(x).webkitTextFillColor)))));
    })()`
	res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{"expression": expression, "awaitPromise": true, "returnByValue": true})
	if err != nil {
		t.Fatal(err)
	}
	inner, _ := res["result"].(map[string]any)
	value, _ := inner["value"].(string)
	var colors []string
	if err := json.Unmarshal([]byte(value), &colors); err != nil || len(colors) != 5 {
		t.Fatalf("mask styles unavailable: %q, %v; CDP result: %v", value, err, res)
	}
	for _, color := range colors {
		if color != "rgba(0, 0, 0, 0)" {
			t.Fatalf("captured input was visible: %v", colors)
		}
	}
	ordinary, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"expression":    "JSON.stringify(['#search','#postal_code','#promo_code'].map(s => getComputedStyle(document.querySelector(s)).webkitTextFillColor))",
		"returnByValue": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ordinaryResult, _ := ordinary["result"].(map[string]any)
	if strings.Contains(fmt.Sprint(ordinaryResult["value"]), "rgba(0, 0, 0, 0)") {
		t.Fatal("ordinary text, postal or promo field was masked")
	}
	button, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"expression":    "getComputedStyle(document.querySelector('#code-button')).webkitTextFillColor",
		"returnByValue": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	buttonResult, _ := button["result"].(map[string]any)
	if buttonResult["value"] == "rgba(0, 0, 0, 0)" {
		t.Fatal("button with a code-like name was masked")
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

func TestCaptureMaskKeepsFramesVisibleInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	otherOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "<!doctype html><input type=password value=synthetic>")
	}))
	defer otherOrigin.Close()
	for _, fixture := range []struct {
		name, body string
		sameOrigin bool
	}{
		{"same origin", `<!doctype html><body><script>window.frameClicks=0</script><iframe srcdoc="<input type=password value=synthetic><script>document.addEventListener('click',()=>parent.frameClicks++)</script>"></iframe>`, true},
		{"other origin", `<!doctype html><body><iframe src="` + otherOrigin.URL + `"></iframe>`, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			cdp, done := maskBrowserSession(t, fixture.body, nil)
			defer done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := cdp.captureFirstFrame(ctx, 60); err != nil {
				t.Fatalf("frame refused capture: %v", err)
			}
			if fixture.sameOrigin {
				res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
					"expression":    "getComputedStyle(document.querySelector('iframe').contentDocument.querySelector('input')).webkitTextFillColor",
					"returnByValue": true,
				})
				if err != nil {
					t.Fatal(err)
				}
				result, _ := res["result"].(map[string]any)
				if result["value"] != "rgba(0, 0, 0, 0)" {
					t.Fatalf("reachable frame input was visible: %v", result["value"])
				}
				position, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
					"expression":    `(() => { const r=document.querySelector('iframe').getBoundingClientRect(); return {x:r.x+r.width/2,y:r.y+r.height/2}; })()`,
					"returnByValue": true,
				})
				if err != nil {
					t.Fatal(err)
				}
				outer, _ := position["result"].(map[string]any)
				point, _ := outer["value"].(map[string]any)
				x, xOK := point["x"].(float64)
				y, yOK := point["y"].(float64)
				if !xOK || !yOK {
					t.Fatalf("frame click point unavailable: %v", point)
				}
				for _, kind := range []string{"mousePressed", "mouseReleased"} {
					if _, err := cdp.command(ctx, "Input.dispatchMouseEvent", map[string]any{
						"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1,
					}); err != nil {
						t.Fatal(err)
					}
				}
				clicked, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{"expression": "window.frameClicks", "returnByValue": true})
				if err != nil {
					t.Fatal(err)
				}
				clickResult, _ := clicked["result"].(map[string]any)
				if clickResult["value"] != float64(1) {
					t.Fatalf("frame did not receive click: %v", clickResult["value"])
				}
			}
			res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
				"expression":    "getComputedStyle(document.querySelector('iframe')).visibility",
				"returnByValue": true,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, _ := res["result"].(map[string]any)
			if result["value"] != "visible" {
				t.Fatalf("capture changed frame visibility: %v", result["value"])
			}
		})
	}
}

func TestCaptureMaskStreamsAfterPageSetsInstallMarkerInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	frames := make(chan screencastFrame, 8)
	cdp, done := maskBrowserSession(t, `<!doctype html><body><script>
      Object.defineProperty(window, '__citadelCaptureMaskInstalled', {value: true});
      Document.prototype.querySelectorAll = () => [];
      Element.prototype.querySelectorAll = () => [];
      CSSStyleDeclaration.prototype.setProperty = () => {};
    </script><style>input{font:64px Arial;color:red;width:760px;height:90px}</style><input id="verification-code" value="SYNTHETIC-CODE">`,
		func(frame screencastFrame) {
			select {
			case frames <- frame:
			default:
				select {
				case <-frames:
				default:
				}
				select {
				case frames <- frame:
				default:
				}
			}
		})
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := cdp.command(ctx, "Page.captureScreenshot", map[string]any{"format": "jpeg"})
	if err != nil {
		t.Fatal(err)
	}
	rawJPEG, err := base64.StdEncoding.DecodeString(raw["data"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if red, _ := redBluePixels(t, rawJPEG); red == 0 {
		t.Fatal("unmasked synthetic field is not visible")
	}
	if err := cdp.startScreencast(60, 800, 600, 1); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case <-frames:
		default:
			goto drained
		}
	}
drained:
	// The stream stays open. A forged marker must not stop its live observer.
	expression := `(() => {
      document.querySelector('#verification-code').setAttribute('style', '-webkit-text-fill-color:red!important');
      const late = document.createElement('input'); late.name = 'otp'; late.value = 'SYNTHETIC-LATE'; document.body.append(late);
      const host = document.createElement('div'); document.body.append(host);
      host.attachShadow({mode:'open'}).innerHTML = '<style>input{font:64px Arial;color:red;width:760px;height:90px}</style><input name="otp" value="SYNTHETIC-OPEN">';
      const marker = document.createElement('div');
      marker.style.cssText = 'position:fixed;top:0;right:0;width:120px;height:120px;background:blue';
      document.body.append(marker);
    })()`
	if _, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{"expression": expression}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case frame := <-frames:
			red, blue := redBluePixels(t, frame.jpeg)
			if blue < 100 {
				continue // a frame from before the mutation
			}
			if red != 0 {
				t.Fatalf("later screencast frame exposed synthetic input color (%d red pixels)", red)
			}
			return
		case <-ctx.Done():
			t.Fatal("screencast did not emit a frame after the field mutation")
		}
	}
}

func TestCaptureMaskObservesFieldsAddedToLateOpenRootInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	frames := make(chan screencastFrame, 8)
	cdp, done := maskBrowserSession(t, `<!doctype html><body><div id="host"></div>`, func(frame screencastFrame) {
		select {
		case frames <- frame:
		default:
		}
	})
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cdp.startScreencast(60, 800, 600, 1); err != nil {
		t.Fatal(err)
	}
	initialObservers := captureMaskObserverCount(t, ctx, cdp)
	for range 3 {
		if err := cdp.ensureCaptureMask(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if count := captureMaskObserverCount(t, ctx, cdp); count != initialObservers {
		t.Fatalf("repeat verification added observers: got %d, want %d", count, initialObservers)
	}
	for {
		select {
		case <-frames:
		default:
			goto drained
		}
	}
drained:
	_, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{"expression": `(() => {
      const root = document.querySelector('#host').attachShadow({mode:'open'});
      root.innerHTML = '<input name="otp" value="SYNTHETIC-FIRST"><div style="width:120px;height:120px;background:blue"></div>';
    })()`})
	if err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case frame := <-frames:
			_, blue := redBluePixels(t, frame.jpeg)
			if blue >= 100 {
				goto remasked
			}
		case <-ctx.Done():
			t.Fatal("late open root did not produce a verified frame")
		}
	}
remasked:
	if count := captureMaskObserverCount(t, ctx, cdp); count != initialObservers+1 {
		t.Fatalf("late open root observer count = %d, want %d", count, initialObservers+1)
	}
	for range 3 {
		if err := cdp.ensureCaptureMask(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if count := captureMaskObserverCount(t, ctx, cdp); count != initialObservers+1 {
		t.Fatalf("repeat verification added open-root observers: got %d", count)
	}
	res, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{
		"expression": `(() => new Promise(resolve => {
        const late = document.createElement('input'); late.name = 'otp'; late.value = 'SYNTHETIC-LATE';
        document.querySelector('#host').shadowRoot.append(late);
        requestAnimationFrame(() => resolve(getComputedStyle(late).webkitTextFillColor));
      }))()`,
		"awaitPromise": true, "returnByValue": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	value, _ := res["result"].(map[string]any)
	if value["value"] != "rgba(0, 0, 0, 0)" {
		t.Fatalf("late open-root input was visible: %v", value["value"])
	}
}

// A closed root created after installation is a documented capture limit, but
// it must not make an already-running stream unusable.
func TestCaptureMaskAllowsLateForeignClosedRootInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	frames := make(chan screencastFrame, 8)
	cdp, done := maskBrowserSession(t, `<!doctype html><body><script>
      const frame = document.createElement('iframe'); document.body.append(frame);
      window.rawAttach = frame.contentWindow.Element.prototype.attachShadow;
      frame.remove();
    </script>`, func(frame screencastFrame) {
		select {
		case frames <- frame:
		default:
		}
	})
	defer done()
	if err := cdp.startScreencast(60, 800, 600, 1); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case <-frames:
		default:
			goto drained
		}
	}
drained:
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := cdp.command(ctx, "Runtime.evaluate", map[string]any{"expression": `setTimeout(() => {
      const host = document.createElement('div'); document.body.append(host);
      const root = window.rawAttach.call(host, {mode:'closed'});
      root.innerHTML = '<style>input{font:64px Arial;color:red;width:760px;height:90px}</style><input value="SYNTHETIC-SECRET">';
    }, 0)`})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-frames:
	case <-ctx.Done():
		t.Fatal("late closed root stopped the stream")
	}
	if _, err := cdp.captureFirstFrame(ctx, 60); err != nil {
		t.Fatalf("late closed root refused later capture: %v", err)
	}
	select {
	case <-cdp.Done():
		t.Fatal("late closed root closed the stream")
	default:
	}
}

func redBluePixels(t *testing.T, jpegBytes []byte) (int, int) {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		t.Fatal(err)
	}
	red, blue := 0, 0
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			if r > 0xb000 && g < 0x6000 && b < 0x6000 {
				red++
			}
			if b > 0xb000 && r < 0x6000 && g < 0x6000 {
				blue++
			}
		}
	}
	return red, blue
}
