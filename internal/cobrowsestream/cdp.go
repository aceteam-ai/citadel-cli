package cobrowsestream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cdpdiscovery"
	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
	"github.com/aceteam-ai/citadel-cli/internal/cobrowsemask"
	"github.com/gorilla/websocket"
)

// cdpHTTPClient bounds the /json target probe so a wedged DevTools endpoint
// cannot hang a viewer connection forever.
var cdpHTTPClient = &http.Client{Timeout: 5 * time.Second, Transport: cdppipe.Transport()}

// cdpTargetURL remains an injection seam for fake Chrome WebSockets.
var cdpTargetURL = defaultCDPTargetURL

// A 32 MiB PNG occupies 44,739,244 base64 bytes; this fixed message budget
// leaves room for its CDP envelope. It is not an aggregate memory bound.
const maxCDPMessageBytes int64 = 64 << 20

func defaultCDPTargetURL(debugPort int) (string, error) {
	return discoverCDPTargetURL(debugPort, cdpHTTPClient)
}

func discoverCDPTargetURL(debugPort int, client *http.Client) (string, error) {
	target, err := cdpdiscovery.Discover(context.Background(), debugPort, client)
	if err != nil {
		return "", err
	}
	return target.WebSocketDebuggerURL, nil
}

// screencastFrame is one decoded CDP Page.screencastFrame event.
type screencastFrame struct {
	// jpeg is the raw image bytes (CDP delivers base64; decoded here once).
	jpeg []byte
	// deviceWidth/deviceHeight are the frame's CDP device dimensions, used to map
	// a viewer's normalized [0,1] input coords to CDP viewport CSS pixels.
	deviceWidth  float64
	deviceHeight float64
}

// cdpClient is a persistent CDP WebSocket to one page target. All writes go
// through send() under writeMu because gorilla panics on concurrent writes and
// this conn is written from three places (the screencast ack in the read loop,
// viewer input dispatch, and lifecycle start/stop).
type cdpClient struct {
	conn *websocket.Conn

	writeMu   sync.Mutex
	idMu      sync.Mutex
	nextID    int
	pendingMu sync.Mutex
	pending   map[int]chan cdpResponse

	// onFrame is invoked only after the frame worker verifies the captured DOM.
	// It must not block for long (it feeds the coalescing single-slot holder).
	onFrame                func(screencastFrame)
	frameQueue             chan screencastFrame
	recorderGuardMu        sync.RWMutex
	onRecorderNavigation   func(string, bool)
	recorderCaptureAllowed func() bool
	unsafeCapture          atomic.Bool
	// captureUnavailable tells the viewer to clear its last verified image
	// while a new frame cannot pass the mask guard.
	captureUnavailable atomic.Bool
	needsMask          atomic.Bool
	openRootIDs        map[int]struct{} // read loop only

	// metaMu guards CSS viewport dimensions used by the input path. A
	// screencast event or the idle-page fallback supplies them.
	metaMu    sync.Mutex
	lastW     float64
	lastH     float64
	maskMu    sync.Mutex
	maskGuard *cobrowsemask.Guard

	// dialogMu binds a native browser dialog to this exact CDP page attachment.
	// A new attachment gets a new random dialog id, so a stale viewer answer
	// cannot act on a different page after a target switch.
	dialogMu      sync.Mutex
	pendingDialog *DialogMessage
	dialogBusy    bool

	closeOnce sync.Once
	done      chan struct{}
}

type cdpResponse struct {
	result map[string]any
	err    error
}

// Client is a persistent request/response CDP connection. The cobrowse stream
// and offline render builtins share the same target resolution, WebSocket
// lifecycle, and serialized-write implementation through this wrapper.
type Client struct{ client *cdpClient }

// DialCDP opens a persistent CDP connection to the first page target exposed on
// debugPort. Callers must Close it.
func DialCDP(debugPort int) (*Client, error) {
	c, err := dialCDP(debugPort, nil)
	if err != nil {
		return nil, err
	}
	return &Client{client: c}, nil
}

// Command sends one CDP request and waits for its matching response or ctx.
func (c *Client) Command(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if c == nil || c.client == nil {
		return nil, fmt.Errorf("CDP client is nil")
	}
	return c.client.command(ctx, method, params)
}

// Done closes when the browser socket closes.
func (c *Client) Done() <-chan struct{} { return c.client.Done() }

// Close detaches the CDP connection and waits for its read loop.
func (c *Client) Close() { c.client.Close() }

// dialCDP resolves the page target for debugPort and opens a persistent CDP
// WebSocket. onFrame receives every screencast frame once startScreencast runs.
func dialCDP(debugPort int, onFrame func(screencastFrame)) (*cdpClient, error) {
	return dialCDPWithReadLimit(debugPort, onFrame, maxCDPMessageBytes)
}

// The private smaller-limit seam lets source fixtures exercise the same dial
// and first-read path without allocating full-size messages. Production uses
// the fixed ceiling above; no caller may disable or increase it here.
func dialCDPWithReadLimit(debugPort int, onFrame func(screencastFrame), readLimit int64) (*cdpClient, error) {
	if readLimit <= 0 || readLimit > maxCDPMessageBytes {
		return nil, fmt.Errorf("CDP read limit is invalid")
	}
	wsURL, err := cdpTargetURL(debugPort)
	if err != nil {
		return nil, err
	}
	return dialCDPURL(wsURL, onFrame, readLimit)
}

// dialCDPURL opens the persistent CDP WebSocket to one already-resolved page
// target. The URL always comes from the node's own loopback discovery.
func dialCDPURL(wsURL string, onFrame func(screencastFrame), readLimit int64) (*cdpClient, error) {
	if readLimit <= 0 || readLimit > maxCDPMessageBytes {
		return nil, fmt.Errorf("CDP read limit is invalid")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Gorilla's read limit counts compressed payload bytes, not expanded data.
	// Pin compression off without changing the shared DefaultDialer or its other
	// behavior, so fragmented uncompressed messages share one finite budget.
	dialer := *cdppipe.Dialer()
	dialer.EnableCompression = false
	conn, response, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("CDP dial: %w", err)
	}
	// The pinned Gorilla dialer accepts an unsolicited compression response
	// even when it made no offer. Refuse every extension response (including
	// empty or duplicate fields) before a reader can expand its first message.
	if response == nil || len(response.Header.Values("Sec-WebSocket-Extensions")) != 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("CDP extensions are not allowed")
	}
	conn.SetReadLimit(readLimit)
	c := &cdpClient{conn: conn, onFrame: onFrame, done: make(chan struct{}), pending: make(map[int]chan cdpResponse), openRootIDs: make(map[int]struct{})}
	if onFrame != nil {
		c.frameQueue = make(chan screencastFrame, 1)
		go c.forwardVerifiedFrames()
	}
	go c.readLoop()
	return c, nil
}

// send writes one JSON message to the CDP conn under the write lock. It does not
// wait for a response; CDP responses and events are handled in readLoop. This
// fire-and-forget model is sufficient here: screencast is event-driven and input
// dispatch does not need the ack to proceed (local RTT, and dropping the wait
// keeps a flooding viewer from serializing on round-trips).
func (c *cdpClient) send(method string, params map[string]any) error {
	_, err := c.writeRequest(method, params, nil)
	return err
}

func (c *cdpClient) writeRequest(method string, params map[string]any, response chan cdpResponse) (int, error) {
	if params == nil {
		params = map[string]any{}
	}
	c.idMu.Lock()
	c.nextID++
	id := c.nextID
	c.idMu.Unlock()
	if response != nil {
		c.pendingMu.Lock()
		c.pending[id] = response
		c.pendingMu.Unlock()
	}

	msg := map[string]any{"id": id, "method": method, "params": params}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := c.conn.WriteJSON(msg); err != nil {
		if response != nil {
			c.pendingMu.Lock()
			delete(c.pending, id)
			c.pendingMu.Unlock()
		}
		return 0, err
	}
	return id, nil
}

func (c *cdpClient) command(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	response := make(chan cdpResponse, 1)
	id, err := c.writeRequest(method, params, response)
	if err != nil {
		return nil, fmt.Errorf("CDP %s write: %w", method, err)
	}
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}()
	select {
	case res := <-response:
		if res.err != nil {
			return nil, fmt.Errorf("CDP %s: %w", method, res.err)
		}
		return res.result, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("CDP %s: %w", method, ctx.Err())
	case <-c.done:
		return nil, fmt.Errorf("CDP %s: connection closed", method)
	}
}

// readLoop dispatches CDP messages until the conn closes. It acknowledges
// screencast frames immediately, queues them for verification, and closes the
// stream when the DOM reports content the mask cannot inspect. Responses to
// our own sends are routed to their waiting command calls.
func (c *cdpClient) readLoop() {
	defer close(c.done)
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result map[string]any  `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			c.pendingMu.Lock()
			response := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.pendingMu.Unlock()
			if response != nil {
				res := cdpResponse{result: msg.Result}
				if len(msg.Error) != 0 && string(msg.Error) != "null" {
					res.err = fmt.Errorf("browser returned %s", string(msg.Error))
				}
				response <- res
			}
			continue
		}
		if c.captureBecameUnsafe(msg.Method, msg.Params) {
			c.unsafeCapture.Store(true)
			go c.Close()
			continue
		}
		if msg.Method == "Page.frameNavigated" {
			c.handleRecorderNavigation(msg.Params)
			continue
		}
		if msg.Method == "Page.javascriptDialogOpening" {
			c.recordDialog(msg.Params)
			continue
		}
		if msg.Method == "Page.javascriptDialogClosed" {
			c.clearDialog()
			continue
		}
		if msg.Method != "Page.screencastFrame" {
			continue // event we ignore
		}
		c.handleScreencastFrame(msg.Params)
	}
}

func (c *cdpClient) setRecorderOriginGuard(onNavigation func(string, bool), captureAllowed func() bool) {
	c.recorderGuardMu.Lock()
	c.onRecorderNavigation = onNavigation
	c.recorderCaptureAllowed = captureAllowed
	c.recorderGuardMu.Unlock()
}

func (c *cdpClient) recorderAllowed() bool {
	c.recorderGuardMu.RLock()
	allowed := c.recorderCaptureAllowed
	c.recorderGuardMu.RUnlock()
	return allowed == nil || allowed()
}

func (c *cdpClient) handleRecorderNavigation(raw json.RawMessage) {
	c.recorderGuardMu.RLock()
	onNavigation := c.onRecorderNavigation
	c.recorderGuardMu.RUnlock()
	if onNavigation == nil {
		return
	}
	var event struct {
		Frame struct {
			ParentID string `json:"parentId"`
			URL      string `json:"url"`
		} `json:"frame"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		onNavigation("", false)
		return
	}
	if event.Frame.ParentID == "" {
		onNavigation(event.Frame.URL, true)
	}
}

// handleScreencastFrame decodes one frame, ACKs it right away, records its
// device dimensions for input mapping, and queues it for verification.
func (c *cdpClient) handleScreencastFrame(raw json.RawMessage) {
	var ev struct {
		Data      string `json:"data"`
		SessionID int    `json:"sessionId"`
		Metadata  struct {
			DeviceWidth  float64 `json:"deviceWidth"`
			DeviceHeight float64 `json:"deviceHeight"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}
	// ACK first and unconditionally: CDP pauses the screencast after a couple of
	// un-acked frames, so acking immediately (BEFORE any viewer write) is what
	// keeps frames flowing. Backpressure is handled downstream by coalescing, not
	// by withholding acks. This ack is load-bearing; a test pins it.
	_ = c.send("Page.screencastFrameAck", map[string]any{"sessionId": ev.SessionID})

	if ev.Metadata.DeviceWidth > 0 && ev.Metadata.DeviceHeight > 0 {
		c.metaMu.Lock()
		c.lastW = ev.Metadata.DeviceWidth
		c.lastH = ev.Metadata.DeviceHeight
		c.metaMu.Unlock()
	}

	img, err := base64.StdEncoding.DecodeString(ev.Data)
	if err != nil || len(img) == 0 {
		return
	}
	if c.frameQueue != nil && !c.unsafeCapture.Load() {
		frame := screencastFrame{
			jpeg:         img,
			deviceWidth:  ev.Metadata.DeviceWidth,
			deviceHeight: ev.Metadata.DeviceHeight,
		}
		// Verification runs off the CDP read loop, which must keep processing
		// command responses. Keep at most one unverified image in memory.
		select {
		case c.frameQueue <- frame:
		default:
		}
	}
}

func (c *cdpClient) captureBecameUnsafe(method string, raw json.RawMessage) bool {
	switch method {
	case "DOM.documentUpdated":
		clear(c.openRootIDs)
		return false
	case "DOM.shadowRootPushed":
		// A new open root needs an isolated-world mask pass before another
		// frame may be published. Closed roots are a documented capture limit.
		var event struct {
			Root struct {
				Type string `json:"shadowRootType"`
				ID   int    `json:"nodeId"`
			} `json:"root"`
		}
		if json.Unmarshal(raw, &event) != nil {
			return true
		}
		switch event.Root.Type {
		case "closed":
			return false
		case "open":
			if event.Root.ID != 0 {
				if _, seen := c.openRootIDs[event.Root.ID]; seen {
					return false
				}
				c.openRootIDs[event.Root.ID] = struct{}{}
			}
			c.needsMask.Store(true)
			return false
		case "user-agent":
			return false
		default:
			return true
		}
	case "DOM.childNodeInserted":
		var event struct {
			Node struct {
				NodeName string `json:"nodeName"`
			} `json:"node"`
		}
		if json.Unmarshal(raw, &event) == nil {
			if cobrowsemask.IsEmbeddedContent(event.Node.NodeName) {
				c.needsMask.Store(true)
				return false
			}
		}
	}
	return false
}

func (c *cdpClient) forwardVerifiedFrames() {
	failures := 0
	for {
		select {
		case <-c.done:
			return
		case frame := <-c.frameQueue:
			if c.unsafeCapture.Load() || !c.recorderAllowed() {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			c.maskMu.Lock()
			guard := c.maskGuard
			c.maskMu.Unlock()
			if guard == nil {
				cancel()
				continue
			}
			call := func(method string, params map[string]any) (map[string]any, error) {
				return c.command(ctx, method, params)
			}
			remask := c.needsMask.Swap(false)
			var err error
			if !remask {
				err = guard.Scan(call)
				if errors.Is(err, cobrowsemask.ErrMaskNeedsRefresh) {
					remask, err = true, nil
				}
			}
			if remask {
				err = guard.Verify(call)
				if err == nil {
					if !c.recorderAllowed() {
						cancel()
						continue
					}
					// The triggering screencast image predates the new mask.
					// Capture a fresh image after verification so an open root
					// does not leave the viewer waiting for another repaint.
					var result map[string]any
					result, err = call("Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 60})
					if err == nil {
						encoded, _ := result["data"].(string)
						if len(encoded) == 0 || len(encoded) > 8*1024*1024 {
							err = fmt.Errorf("masked screenshot unavailable")
						} else {
							frame.jpeg, err = base64.StdEncoding.DecodeString(encoded)
							if len(frame.jpeg) == 0 {
								err = fmt.Errorf("masked screenshot unavailable")
							}
						}
					}
				}
			}
			cancel()
			if err != nil {
				// This frame has not passed the capture guard. A DOM read may time
				// out or race an iframe navigation. Keep the viewer unavailable
				// and back off retries instead of spinning on every repaint.
				c.captureUnavailable.Store(true)
				failures++
				backoff := 100 * time.Millisecond << min(failures-1, 4)
				c.needsMask.Store(true)
				// Retry even when the page stops repainting. Keep only the latest
				// pending frame; Verify captures a fresh image after masking.
				timer := time.NewTimer(backoff)
				select {
				case <-timer.C:
					select {
					case c.frameQueue <- frame:
					default:
					}
				case <-c.done:
					timer.Stop()
					return
				}
				continue
			}
			if !c.unsafeCapture.Load() && !c.needsMask.Load() && c.recorderAllowed() {
				failures = 0
				c.captureUnavailable.Store(false)
				c.onFrame(frame)
			}
		}
	}
}

// Done returns a channel closed when the CDP read loop ends (the socket closed
// or the browser died). The viewer handler selects on it so a session that stops
// out from under a live viewer tears the viewer down promptly.
func (c *cdpClient) Done() <-chan struct{} { return c.done }

// startScreencast enables the Page domain and begins a JPEG screencast. everyNth
// throttles capture at the source (Chrome only emits every Nth frame), the first
// coarse backpressure lever before the coalescing holder.
func (c *cdpClient) startScreencast(quality, maxWidth, maxHeight, everyNth int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.ensureCaptureMask(ctx); err != nil {
		return err
	}
	return c.send("Page.startScreencast", map[string]any{
		"format":        "jpeg",
		"quality":       quality,
		"maxWidth":      maxWidth,
		"maxHeight":     maxHeight,
		"everyNthFrame": everyNth,
	})
}

// captureFirstFrame asks Chrome for one current JPEG and its CSS viewport
// dimensions when an idle page has not produced a screencast frame. Input
// uses CSS coordinates, so JPEG pixel dimensions are not a safe substitute.
func (c *cdpClient) captureFirstFrame(ctx context.Context, quality int) ([]byte, error) {
	if err := c.ensureCaptureMask(ctx); err != nil {
		return nil, err
	}
	result, err := c.command(ctx, "Page.captureScreenshot", map[string]any{
		"format":  "jpeg",
		"quality": quality,
	})
	if err != nil {
		return nil, err
	}
	encoded, ok := result["data"].(string)
	if !ok || len(encoded) == 0 || len(encoded) > 8*1024*1024 {
		return nil, fmt.Errorf("CDP screenshot missing or too large")
	}
	jpeg, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(jpeg) == 0 {
		return nil, fmt.Errorf("CDP screenshot invalid JPEG data")
	}
	metrics, err := c.command(ctx, "Page.getLayoutMetrics", nil)
	if err != nil {
		return nil, err
	}
	viewport, ok := metrics["cssVisualViewport"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("CDP CSS viewport unavailable")
	}
	w, wOK := viewport["clientWidth"].(float64)
	h, hOK := viewport["clientHeight"].(float64)
	if !wOK || !hOK || w <= 0 || h <= 0 || w > 16384 || h > 16384 || math.IsNaN(w) || math.IsNaN(h) || math.IsInf(w, 0) || math.IsInf(h, 0) {
		return nil, fmt.Errorf("CDP CSS viewport invalid")
	}
	c.metaMu.Lock()
	if c.lastW <= 0 || c.lastH <= 0 {
		c.lastW, c.lastH = w, h
	}
	c.metaMu.Unlock()
	return jpeg, nil
}

func (c *cdpClient) ensureCaptureMask(ctx context.Context) error {
	c.maskMu.Lock()
	defer c.maskMu.Unlock()
	call := func(method string, params map[string]any) (map[string]any, error) {
		return c.command(ctx, method, params)
	}
	if c.maskGuard != nil {
		return c.maskGuard.Verify(call)
	}
	guard, err := cobrowsemask.Install(call)
	if err != nil {
		return err
	}
	c.maskGuard = guard
	return nil
}

// stopScreencast asks Chrome to stop emitting frames. Best-effort politeness:
// Chrome also detaches when the CDP socket closes, so Close() is the real no-leak
// guarantee, not this call.
func (c *cdpClient) stopScreencast() { _ = c.send("Page.stopScreencast", nil) }

// dispatchMouse maps a viewer mouse event (normalized coords) to CDP viewport
// CSS pixels using the latest viewport dimensions, then dispatches it.
func (c *cdpClient) dispatchMouse(m InputMessage) error {
	c.metaMu.Lock()
	w, h := c.lastW, c.lastH
	c.metaMu.Unlock()
	if w <= 0 || h <= 0 {
		// No frame seen yet: nothing sane to map against; drop the event rather
		// than dispatch at (0,0).
		return nil
	}
	params := map[string]any{
		"type":       m.Event,
		"x":          clamp01(m.X) * w,
		"y":          clamp01(m.Y) * h,
		"button":     mouseButton(m.Button),
		"buttons":    m.Buttons,
		"clickCount": m.ClickCount,
		"modifiers":  m.Modifiers,
	}
	if m.Event == "mouseWheel" {
		params["deltaX"] = m.DeltaX
		params["deltaY"] = m.DeltaY
	}
	return c.send("Input.dispatchMouseEvent", params)
}

// dispatchKey forwards a viewer key event straight to CDP.
func (c *cdpClient) dispatchKey(m InputMessage) error {
	return c.send("Input.dispatchKeyEvent", keyParams(m))
}

// keyParams builds the CDP key event for a viewer key message. A non-printing
// key goes out as rawKeyDown, which never produces a keypress, and Chrome
// submits a form on the keypress that Enter generates. A real Enter press is a
// keyDown carrying text "\r", windowsVirtualKeyCode 13 and code "Enter", so
// that is what Enter always becomes, whatever the viewer sent.
func keyParams(m InputMessage) map[string]any {
	params := map[string]any{
		"type":      m.KeyEvent,
		"modifiers": m.Modifiers,
	}
	if m.Key != "" {
		params["key"] = m.Key
	}
	if m.Code != "" {
		params["code"] = m.Code
	}
	if m.Text != "" {
		params["text"] = m.Text
	}
	if m.KeyCode != 0 {
		params["windowsVirtualKeyCode"] = m.KeyCode
	}
	if m.Key == "Enter" && (m.KeyEvent == "rawKeyDown" || m.KeyEvent == "keyDown") && m.Modifiers&(1|2|4) == 0 {
		params["type"] = "keyDown"
		params["code"] = "Enter"
		params["text"] = "\r"
		params["windowsVirtualKeyCode"] = 13
	}
	return params
}

// selectAt probes or updates a native select at the viewport point. Browser
// popup menus live outside the page and ignore forwarded mouse clicks, so the
// viewer presents options in its own UI and applies the choice through the DOM.
func (c *cdpClient) selectAt(m InputMessage) (map[string]any, error) {
	c.metaMu.Lock()
	w, h := c.lastW, c.lastH
	c.metaMu.Unlock()
	if w <= 0 || h <= 0 {
		return nil, nil
	}
	valueJSON, _ := json.Marshal(m.Value)
	mode := "probe"
	if m.Type == InputTypeSelect {
		mode = "select"
	}
	expr := fmt.Sprintf(`(function(){
		const el = document.elementFromPoint(%f, %f);
		if (!(el instanceof HTMLSelectElement)) return null;
		if (%q === "probe") return {type: "select_options", options: Array.from(el.options).map(o => ({value: o.value, label: o.label, disabled: el.matches(":disabled") || o.disabled || o.parentElement?.disabled || false}))};
		const option = Array.from(el.options).find(o => o.value === %s);
		if (el.matches(":disabled") || !option || option.disabled || option.parentElement?.disabled) return {type: "select_error", message: "Option unavailable"};
		Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value").set.call(el, option.value);
		el.dispatchEvent(new Event("input", {bubbles: true}));
		el.dispatchEvent(new Event("change", {bubbles: true}));
		return {type: "select_result", value: el.value};
	})()`, clamp01(m.X)*w, clamp01(m.Y)*h, mode, string(valueJSON))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := c.command(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
	if err != nil {
		return nil, err
	}
	if res["exceptionDetails"] != nil {
		return nil, fmt.Errorf("select script failed")
	}
	remote, ok := res["result"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("select returned no result")
	}
	value, ok := remote["value"].(map[string]any)
	if !ok {
		return nil, nil
	}
	value["x"], value["y"] = m.X, m.Y
	return value, nil
}

// readSelection reads only the current, visible DOM selection. It never reads
// the browser clipboard or an input value. Error codes are fixed so neither
// logs nor audit can accidentally carry page text.
func (c *cdpClient) readSelection() (string, string) {
	if c.unsafeCapture.Load() || c.captureUnavailable.Load() {
		return "", "unavailable"
	}
	const expr = `(function(){
		const selection = window.getSelection();
		if (!selection || selection.rangeCount !== 1 || selection.isCollapsed) return {error:"empty"};
		const active = document.activeElement;
		if (active && /^(INPUT|TEXTAREA)$/i.test(active.tagName)) return {error:"forbidden"};
		const range = selection.getRangeAt(0);
		if (range.startContainer.getRootNode() !== document ||
			range.endContainer.getRootNode() !== document) return {error:"hidden"};
		const text = selection.toString();
		if (!text) return {error:"empty"};
		if (text.length > 4096 || new TextEncoder().encode(text).length > 4096) return {error:"too_large"};
		const visibleColor = color => {
			if (color === "transparent") return false;
			const match = /^(?:rgba?|color)\((.*)\)$/i.exec(color);
			if (!match) return false;
			const value = match[1];
			const alpha = value.includes("/") ? value.split("/").pop().trim() :
				value.split(",").length === 4 ? value.split(",")[3].trim() : "1";
			return Number.isFinite(Number(alpha)) && Number(alpha) > 0;
		};
		const visible = (node, rects) => {
			const element = node.parentElement;
			if (!element || !rects.length) return false;
			for (let el = element; el; el = el.parentElement) {
				if (el.hidden || el.inert || el.getAttribute("aria-hidden") === "true" ||
					/^(INPUT|TEXTAREA)$/i.test(el.tagName) || el.getAttribute("type") === "password") return false;
				const style = getComputedStyle(el);
				if (style.display === "none" || style.visibility !== "visible" ||
					style.contentVisibility === "hidden" || Number(style.opacity) === 0 ||
					style.clip !== "auto" || style.clipPath !== "none" ||
					(style.webkitTextSecurity && style.webkitTextSecurity !== "none") ||
					!visibleColor(style.color) || !visibleColor(style.webkitTextFillColor)) return false;
				const bounds = el.getBoundingClientRect();
				for (const r of rects) {
					if (style.overflowX !== "visible" && (r.left < bounds.left || r.right > bounds.right)) return false;
					if (style.overflowY !== "visible" && (r.top < bounds.top || r.bottom > bounds.bottom)) return false;
				}
			}
			return rects.every(r => {
				if (r.width <= 0 || r.height <= 0 || r.left < 0 || r.top < 0 ||
					r.right > innerWidth || r.bottom > innerHeight) return false;
				const hit = document.elementFromPoint((r.left + r.right) / 2, (r.top + r.bottom) / 2);
				return hit && (hit === element || element.contains(hit) || hit.contains(element));
			});
		};
		const root = range.commonAncestorContainer;
		const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
		let node = root.nodeType === Node.TEXT_NODE ? root : walker.nextNode();
		let count = 0;
		let visibleCount = 0;
		for (; node; node = walker.nextNode()) {
			if (!range.intersectsNode(node)) continue;
			if (++count > 256) return {error:"too_complex"};
			const slice = document.createRange();
			slice.selectNodeContents(node);
			if (slice.compareBoundaryPoints(Range.START_TO_START, range) < 0)
				slice.setStart(range.startContainer, range.startOffset);
			if (slice.compareBoundaryPoints(Range.END_TO_END, range) > 0)
				slice.setEnd(range.endContainer, range.endOffset);
			const rects = Array.from(slice.getClientRects()).filter(r => r.width > 0 && r.height > 0);
			if (!slice.toString().trim() && rects.length === 0) continue;
			if (!visible(node, rects)) return {error:"hidden"};
			visibleCount++;
		}
		return visibleCount ? {text} : {error:"hidden"};
	})()`
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	frameTree, err := c.command(ctx, "Page.getFrameTree", nil)
	if err != nil {
		return "", "unavailable"
	}
	tree, _ := frameTree["frameTree"].(map[string]any)
	frame, _ := tree["frame"].(map[string]any)
	frameID, _ := frame["id"].(string)
	if frameID == "" {
		return "", "unavailable"
	}
	world, err := c.command(ctx, "Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-selection-read"})
	if err != nil || world["executionContextId"] == nil {
		return "", "unavailable"
	}
	res, err := c.command(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "contextId": world["executionContextId"]})
	if c.unsafeCapture.Load() || c.captureUnavailable.Load() {
		return "", "unavailable"
	}
	if err != nil || res["exceptionDetails"] != nil {
		return "", "unavailable"
	}
	remote, ok := res["result"].(map[string]any)
	if !ok {
		return "", "unavailable"
	}
	value, ok := remote["value"].(map[string]any)
	if !ok {
		return "", "unavailable"
	}
	if code, ok := value["error"].(string); ok {
		switch code {
		case "empty", "forbidden", "hidden", "too_large", "too_complex":
			return "", code
		default:
			return "", "unavailable"
		}
	}
	text, ok := value["text"].(string)
	if !ok || text == "" || len(text) > maxSelectionBytes {
		return "", "too_large"
	}
	return text, ""
}

// mouseButton defaults an empty/unknown button to "none" so a bare mouseMoved
// (no button) is valid CDP.
func mouseButton(b string) string {
	switch b {
	case "left", "middle", "right", "back", "forward":
		return b
	default:
		return "none"
	}
}

// Close tears the CDP socket down exactly once and waits for the read loop to
// drain. Closing the socket is what detaches CDP from the page (no leaked
// attachment), independent of any prior stopScreencast.
func (c *cdpClient) Close() {
	c.closeOnce.Do(func() {
		c.maskMu.Lock()
		guard := c.maskGuard
		c.maskMu.Unlock()
		if guard != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			guard.Stop(func(method string, params map[string]any) (map[string]any, error) {
				return c.command(ctx, method, params)
			})
			cancel()
		}
		c.writeMu.Lock()
		_ = c.conn.Close()
		c.writeMu.Unlock()
	})
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
}
