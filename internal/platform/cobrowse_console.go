// Console capture for co-browse sessions (citadel-cli#2659).
//
// While a session runs, one CDP connection per open page follows its console:
// console API calls, uncaught exceptions and browser log entries. The entries
// live in consoleRing, which ends with the session. Their text is
// page content: it is never logged and never put in the registry record.
package platform

import (
	"bytes"
	"context"
	"io"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cdpdiscovery"
	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
)

// ConsoleCaptureV1 is the status capability value for console_read.
const ConsoleCaptureV1 = "console_capture_v1"

// maxConsoleMessageBytes bounds the memory one browser message may use. A
// larger one is recorded without its text. It is not a socket read limit:
// that would drop the connection, and the browser would send the same
// message again on the next one.
const maxConsoleMessageBytes = 1 << 20

// ConsoleRead returns captured console entries. Like every agent read it is
// refused while a human drives or the active page is refused.
func (m *CobrowseSessionManager) ConsoleRead(id string, since uint64, limit int) (ConsolePage, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return ConsolePage{}, err
	}
	p, err := s.pinAction()
	if err != nil {
		return ConsolePage{}, err
	}
	if err := s.driverFence(p); err != nil {
		return ConsolePage{}, err
	}
	return s.console.read(since, limit), nil
}

// consoleCursor is the browser time of the newest event seen per source. A new
// connection makes the browser replay the page's earlier events, and the cursor
// drops the ones already recorded.
type consoleCursor struct {
	runtime, log float64
	oversized    bool // a too-large message was already noted
}

type consoleFollower struct {
	cancel context.CancelFunc
	done   chan struct{}
	cursor consoleCursor
}

func (f *consoleFollower) running() bool {
	select {
	case <-f.done:
		return false
	default:
		return true
	}
}

// watchConsole keeps one follower on every open page the policy admits, until
// the session stops. A dropped connection is dialed again on the next pass.
func (s *cobrowseSession) watchConsole(port int, stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pages := map[string]*consoleFollower{}
	for s.browserAlive(port) {
		if targets, err := s.consoleTargets(ctx, port); err == nil {
			open := make(map[string]bool, len(targets))
			for _, tg := range targets {
				open[tg.ID] = true
				f := pages[tg.ID]
				if f != nil && f.running() {
					continue
				}
				next := &consoleFollower{done: make(chan struct{})}
				if f != nil {
					next.cursor = f.cursor
				}
				var fctx context.Context
				fctx, next.cancel = context.WithCancel(ctx)
				pages[tg.ID] = next
				go func() {
					defer close(next.done)
					defer next.cancel()
					s.followConsole(fctx, port, tg.WebSocketDebuggerURL, &next.cursor)
				}()
			}
			for id, f := range pages {
				if !open[id] {
					f.cancel()
					delete(pages, id)
				}
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(chooserDelay()):
		}
	}
}

// consoleTargets lists the pages to follow: every admitted page of a tracking
// session, else the session's one page. Browser sign-in pages are never read.
func (s *cobrowseSession) consoleTargets(parent context.Context, port int) ([]cdpTarget, error) {
	if !s.ownsBrowserAt(port) {
		return nil, errCDPImpostor
	}
	ctx, cancel := context.WithTimeout(parent, targetSyncTimeout)
	defer cancel()
	s.mu.Lock()
	tracking := s.tracking
	s.mu.Unlock()
	var list []cdpTarget
	if tracking {
		set := targetSetFor(port)
		if _, err := set.sync(ctx, port); err != nil {
			return nil, err
		}
		set.mu.Lock()
		for _, tg := range set.list {
			if tg.ID != set.refusedID {
				list = append(list, tg)
			}
		}
		set.mu.Unlock()
	} else {
		tg, err := pickTargetContext(ctx, port)
		if err != nil {
			return nil, err
		}
		list = []cdpdiscovery.Target{tg}
	}
	out := list[:0]
	for _, tg := range list {
		if _, signin := browserSigninURL(tg.URL); !signin && tg.WebSocketDebuggerURL != "" {
			out = append(out, tg)
		}
	}
	return out, nil
}

// ownsBrowserAt reports whether port still serves this session's own browser: a
// dead port may be reused by another one.
func (s *cobrowseSession) ownsBrowserAt(port int) bool {
	s.mu.Lock()
	want := ""
	if s.proc != nil {
		want = s.proc.browserID
	}
	s.mu.Unlock()
	return want != "" && verifyCDPBrowserID(port, want) == nil
}

// consoleAdmits reports whether a document at rawURL may be captured: never a
// browser sign-in page, and in a tracking session only what the policy admits.
// A verdict that does not come in time is a refusal.
func (s *cobrowseSession) consoleAdmits(parent context.Context, port int, rawURL string) bool {
	if _, signin := browserSigninURL(rawURL); signin {
		return false
	}
	s.mu.Lock()
	tracking := s.tracking
	s.mu.Unlock()
	if !tracking {
		return true
	}
	ctx, cancel := context.WithTimeout(parent, targetSyncTimeout)
	defer cancel()
	return targetSetFor(port).admits(ctx, rawURL) == nil
}

// The ids of followConsole's setup calls. The order matters: the document is
// known, and later navigations reported, before the browser replays anything.
const (
	consolePageEnable = iota + 1
	consoleFrameTree
	consoleRuntimeEnable
	consoleLogEnable
)

// followConsole records one page's console until the connection or ctx ends.
//
// Recording is decided per document. The browser names a new main document
// before it sends anything that document printed, so nothing more is read until
// the policy has answered for its address; the events wait in the connection.
func (s *cobrowseSession) followConsole(ctx context.Context, port int, wsURL string, cursor *consoleCursor) {
	if !s.ownsBrowserAt(port) {
		return
	}
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	ws, _, err := cdppipe.Dialer().DialContext(dctx, wsURL, nil)
	dcancel()
	if err != nil {
		return
	}
	defer ws.Close()
	defer context.AfterFunc(ctx, func() { _ = ws.Close() })()
	for i, method := range []string{"Page.enable", "Page.getFrameTree", "Runtime.enable", "Log.enable"} {
		_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := ws.WriteJSON(map[string]any{"id": i + 1, "method": method, "params": map[string]any{}}); err != nil {
			return
		}
	}
	q := &consoleQueue{ring: &s.console, ws: ws, lastID: consoleLogEnable}
	defer q.flush()
	seen := *cursor // what earlier connections already delivered
	admitted, replaying := false, true
	for {
		_, r, err := ws.NextReader()
		if err != nil {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r, maxConsoleMessageBytes+1))
		if err != nil {
			return
		}
		if len(raw) > maxConsoleMessageBytes {
			// NextReader discards the rest of the message.
			head := raw[:256]
			if bytes.Contains(head, []byte(`"Page.frameNavigated"`)) && !bytes.Contains(head, []byte(`"parentId":`)) {
				admitted = false // an address too long to judge
				continue
			}
			if admitted && bytes.Contains(head, []byte(`"Runtime.consoleAPICalled"`)) && !(replaying && seen.oversized) && !s.humanDriving() {
				cursor.oversized = true
				q.add(consoleEvent{ConsoleEntry: ConsoleEntry{Level: "warning", Text: "a console message was too large to capture", Time: consoleTime(0)}}, float64(time.Now().UnixMilli()))
			}
			continue
		}
		if address, ok := mainDocument(raw); ok {
			admitted = s.consoleAdmits(ctx, port, address)
			continue
		}
		e, at, ok := parseConsoleEvent(raw)
		if !ok {
			if q.reply(raw) == consoleRuntimeEnable {
				replaying = false
			}
			continue
		}
		last, replayed := &cursor.runtime, at <= seen.runtime
		if e.fromLog {
			last, replayed = &cursor.log, at <= seen.log
		}
		*last = max(*last, at)
		// What a page prints while a human drives stays out, like every other
		// agent read during a handoff.
		if admitted && !replayed && !s.humanDriving() {
			q.add(e, at)
		}
	}
}

func (s *cobrowseSession) humanDriving() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.humanDrivingLocked()
}
