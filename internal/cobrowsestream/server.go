package cobrowsestream

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
	"github.com/gorilla/websocket"
)

const (
	// writeWait is the deadline for a single WebSocket write to the viewer.
	writeWait = 10 * time.Second
	// pongWait / pingPeriod keep the viewer connection alive and, crucially,
	// detect a dead viewer promptly so the session flips back out of "attached".
	pongWait   = 60 * time.Second
	pingPeriod = 25 * time.Second
	// viewerReadLimit bounds an input frame; CDP input JSON is tiny.
	viewerReadLimit = 8 * 1024
)

// Session is the slice of the co-browse session manager this server needs. It is
// an interface so the streaming server is unit-testable without a real browser
// (a fake Session + a fake CDP endpoint), and so the manager (#793) needs no
// edits -- NewManagerSession adapts the existing exported API.
type Session interface {
	// AttachTarget returns the CDP debug port for a session that is attachable
	// right now (running, with a live debug port). ok is false for an unknown,
	// still-launching, or exited session.
	AttachTarget(id string) (debugPort int, ok bool)
	// MarkAttached flips the session to attached when a viewer connects.
	MarkAttached(id string) bool
	// MarkDetached returns the session to running when the viewer disconnects.
	MarkDetached(id string) bool
	// ViewerHasControl is true only after explicit handoff. It is checked on
	// every input frame so resume can revoke control while the stream stays open.
	ViewerHasControl(id string) bool
}

// RecordingInputSession is an optional fail-closed pause hook for any parsed
// viewer input, including input from an observing viewer.
type RecordingInputSession interface {
	PauseRecordingForInput(id string)
}

// SessionActivity is an optional Session extension reporting when the agent
// last ran an action on a session (citadel-cli#1631). The stream writer treats
// the session as ACTIVE for agentActionWindow after that moment, so agent-driven
// repaints stream at the active rate even while no viewer is sending input. A
// Session without it is paced by viewer input recency alone.
type SessionActivity interface {
	Session
	// LastActionAt returns when the agent last acted on the session; ok is
	// false when no action is recorded.
	LastActionAt(id string) (time.Time, bool)
}

// TargetSession is a Session that also tracks the session's open pages (tabs
// and popups). The stream follows the active page, tells the viewer the list,
// and applies the viewer's choice. A Session without it streams the first page.
type TargetSession interface {
	Session
	// Targets synchronizes with the browser and returns the open pages.
	Targets(id string) (TargetSnapshot, error)
	// SwitchTarget makes a page active; CloseTarget closes one. Both are for
	// the user who has taken control.
	SwitchTarget(id, target string) error
	CloseTarget(id, target string) error
}

// FileChooserSession can report a pending chooser to an authenticated viewer.
// The report alone grants no file attach authority.
type FileChooserSession interface {
	Session
	FileChooser(id string) (FileChooserMessage, bool)
}

// FileAttachSession is a Session that lets the viewer answer the page's
// pending file chooser with a staged file (citadel-cli#1723). A Session without
// it ignores file_attach input, even if it reports a read-only chooser.
type FileAttachSession interface {
	FileChooserSession
	// AttachStagedFile fills the chooser's input with one staged file. reason
	// is empty on success, else a fixed code (see FileAttachResult).
	AttachStagedFile(ctx context.Context, id string, backendNodeID int, stagedName string) (reason string)
}

// EffectDecisionSession lets the attached viewer allow or deny one request a
// held-effects session paused. It is the human channel for that decision: no
// job, MCP tool or session action reaches it.
type EffectDecisionSession interface {
	Session
	// DecideHeldEffect returns "" on success, else a fixed code (see
	// EffectDecisionResult).
	DecideHeldEffect(id, effectID string, allow bool) (reason string)
}

// EffectApprovalSession shows the attached viewer what each held request would
// send (origin, path with query, field values with credentials masked), so the
// human decides on the request itself. The presentation goes only to the
// viewer connection: the stream never logs it.
type EffectApprovalSession interface {
	HeldEffectApprovals(id string) ([]effectguard.Approval, bool)
}

// HeldEffectSession reports the live, redacted browser holds to an attached
// viewer. A missing or inactive guard returns an empty offer.
type HeldEffectSession interface {
	Session
	HeldEffects(id string) HeldEffectMessage
}

// TargetSnapshot is the pages of a session at one moment.
type TargetSnapshot struct {
	Active string
	// ActiveWebSocketURL is the active page's loopback debugger URL.
	ActiveWebSocketURL string
	Targets            []TargetInfo
}

// Logger matches the deskstream/VNC/terminal server logger interface.
type Logger interface {
	Printf(format string, v ...interface{})
}

type stdLogger struct{ l *log.Logger }

func (s *stdLogger) Printf(format string, v ...interface{}) { s.l.Printf(format, v...) }

type noOpLogger struct{}

func (n *noOpLogger) Printf(format string, v ...interface{}) {}

// Config configures the co-browse stream server.
type Config struct {
	Host             string                  // bind host (default "127.0.0.1")
	Port             int                     // bind port (default services.CobrowseStreamPort, see cmd wiring)
	FilesAllowed     func() bool             // live node Files permission; unset denies direct staging
	PermissionSource config.PermissionSource // live Browser policy for direct viewer streams
	Quality          int                     // JPEG quality 1-100 (default 60)
	MaxWidth         int                     // screencast max width in px (default 1440)
	MaxHeight        int                     // screencast max height in px (default 900)
	EveryNth         int                     // capture every Nth frame at the source (default 1)
	// MaxFPS caps frames sent per second while the stream is ACTIVE (the viewer
	// sent input in the last 30s, or an agent session action ran in the last
	// 5s). Default 10. A stream start may cap it further with a max_fps hint.
	MaxFPS int
	// WatchFPS caps frames sent per second while the stream is only being
	// watched (neither activity signal is recent). Default 2.
	WatchFPS int
}

const (
	// defaultMaxFPS is the active-rate cap when neither Config nor a start
	// payload hint sets one (citadel-cli#1631).
	defaultMaxFPS = 10
	// defaultWatchFPS is the watching-rate cap: a static-looking stream needs
	// only a couple of frames per second.
	defaultWatchFPS = 2
	// activeInputWindow is how recently a viewer must have sent input for the
	// stream to count as ACTIVE.
	activeInputWindow = 30 * time.Second
	// agentActionWindow is how recently an agent session action must have run
	// for the stream to count as ACTIVE.
	agentActionWindow = 5 * time.Second
)

func (c *Config) applyDefaults() {
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.Quality <= 0 || c.Quality > 100 {
		c.Quality = 60
	}
	if c.MaxWidth <= 0 {
		c.MaxWidth = 1440
	}
	if c.MaxHeight <= 0 {
		c.MaxHeight = 900
	}
	if c.EveryNth <= 0 {
		c.EveryNth = 1
	}
	if c.MaxFPS <= 0 {
		c.MaxFPS = defaultMaxFPS
	}
	if c.WatchFPS <= 0 {
		c.WatchFPS = defaultWatchFPS
	}
}

// Server screencasts one co-browse session to a viewer and forwards the viewer's
// input back, over a binary+text WebSocket. It mirrors the deskstream server's
// mesh exposure: it listens on localhost and on any tsnet VPN listeners attached
// via AddListener, with no application-layer auth (the tsnet mesh is the trust
// boundary). The newest viewer owns the stream and input for a session.
type Server struct {
	cfg     Config
	session Session

	logger   Logger
	upgrader websocket.Upgrader

	mu             sync.Mutex
	running        bool
	httpServer     *http.Server
	boundAddr      string
	extraListeners []net.Listener
	// active maps a session id to the newest viewer's claim. Stop can proactively
	// drop live viewers, and old viewers cannot apply input after a takeover.
	active           map[string]*viewerClaim
	stageSlots       chan struct{}
	stageReadTimeout time.Duration

	activeConns int64
	totalConns  int64
}

// NewServer creates a co-browse stream server bound to the given session manager.
func NewServer(cfg Config, session Session) *Server {
	cfg.applyDefaults()
	s := &Server{
		cfg:              cfg,
		session:          session,
		logger:           &stdLogger{l: log.New(os.Stderr, "[cobrowse-stream] ", log.LstdFlags)},
		active:           make(map[string]*viewerClaim),
		stageSlots:       make(chan struct{}, maxConcurrentStageFiles),
		stageReadTimeout: time.Minute,
	}
	s.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 64 * 1024,
		// Start wraps both listeners in guardLocalhost, which refuses browser
		// Origin before this upgrade. Mounted handlers supply their own policy.
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	return s
}

// SetSilent switches to a no-op logger (TUI mode).
func (s *Server) SetSilent() { s.logger = &noOpLogger{} }

// Port returns the configured port.
func (s *Server) Port() int { return s.cfg.Port }

// BoundAddr returns the primary localhost listener's actual address once Start
// has run (useful when Port is 0 for an ephemeral bind), or "" before Start.
func (s *Server) BoundAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

// ActiveConnections returns the number of live viewer sessions.
func (s *Server) ActiveConnections() int64 { return atomic.LoadInt64(&s.activeConns) }

// AddListener registers an additional net.Listener (e.g. a tsnet VPN listener)
// the server also serves on. If already running it begins serving immediately,
// so a VPN listener can be re-attached after a tsnet reconnect without a restart
// (mirrors deskstream #317).
func (s *Server) AddListener(ln net.Listener) {
	s.mu.Lock()
	s.extraListeners = append(s.extraListeners, ln)
	running := s.running
	httpServer := s.httpServer
	s.mu.Unlock()

	if running && httpServer != nil {
		s.logger.Printf("also listening on %s (VPN, hot-attached)", ln.Addr())
		go func() {
			if err := httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
				s.logger.Printf("VPN listener error: %v", err)
			}
		}()
	}
}

// RemoveListener drops a previously added extra listener from tracking so a
// session that re-attaches a VPN listener across reconnects does not accumulate
// dead references. It does not close the listener.
func (s *Server) RemoveListener(ln net.Listener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, l := range s.extraListeners {
		if l == ln {
			s.extraListeners = append(s.extraListeners[:i], s.extraListeners[i+1:]...)
			return
		}
	}
}

// Start begins accepting viewer connections on localhost plus any extra listeners.
func (s *Server) Start() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return fmt.Errorf("cobrowse stream server already running")
	}

	mux := http.NewServeMux()
	mux.HandleFunc(StreamPath, s.guardLocalhost(s.handleStream))
	// /health is guarded too (citadel-cli#1872): a DNS-rebinding page or a
	// browser on the node must not read {"active":N}. Remote mesh peers still
	// pass, exactly as for the stream route.
	mux.HandleFunc(HealthPath, s.guardLocalhost(s.handleHealth))

	s.httpServer = &http.Server{
		Handler: mux,
		// No write timeout: a stream connection is long-lived. Per-message write
		// deadlines are set on each frame inside the handler.
		ReadHeaderTimeout: 15 * time.Second,
	}

	addr := fmt.Sprintf("%s:%d", s.cfg.Host, s.cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.httpServer = nil
		s.mu.Unlock()
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	s.running = true
	s.boundAddr = ln.Addr().String()
	extras := append([]net.Listener(nil), s.extraListeners...)
	httpServer := s.httpServer
	s.mu.Unlock()

	s.logger.Printf("listening on %s", ln.Addr())
	go func() {
		if err := httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Printf("server error: %v", err)
		}
	}()
	for _, extra := range extras {
		extra := extra
		s.logger.Printf("also listening on %s (VPN)", extra.Addr())
		go func() {
			if err := httpServer.Serve(extra); err != nil && err != http.ErrServerClosed {
				s.logger.Printf("VPN listener error: %v", err)
			}
		}()
	}
	return nil
}

// Stop gracefully shuts the server down, proactively cancelling any live viewer
// so its CDP attachment is torn down (no leak) before the HTTP server closes.
func (s *Server) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	s.running = false
	httpServer := s.httpServer
	s.httpServer = nil
	cancels := make([]context.CancelFunc, 0, len(s.active))
	for _, vc := range s.active {
		cancels = append(cancels, vc.cancel)
	}
	s.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	if httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	}
	s.logger.Printf("stopped (total=%d)", atomic.LoadInt64(&s.totalConns))
}

// IsRunning reports whether the server is running.
func (s *Server) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"status":"ok","active":%d}`, atomic.LoadInt64(&s.activeConns))
}

// viewerClaim is the identity token for one live viewer of a session, held in
// the active map so release can drop only its OWN claim.
type viewerClaim struct {
	cancel     context.CancelFunc
	superseded atomic.Bool // a newer viewer took the stream
	ended      atomic.Bool // the connection is tearing down
	// gate is read-held while an action of this viewer runs and write-locked to
	// drain them. It is per viewer, so a slow action never blocks another
	// session, and the viewer's own reader can still answer "busy".
	gate sync.RWMutex
}

// drain returns once no action of this viewer is running. The caller has
// already set superseded or ended, so no new one can start.
func (vc *viewerClaim) drain() {
	vc.gate.Lock()
	defer vc.gate.Unlock()
}

// claim replaces the prior viewer. The old stream is cancelled, but the session
// stays attached so explicit driver handoff survives takeover. It returns after
// the old viewer's running actions finish, so none can land under the new one.
func (s *Server) claim(id string, cancel context.CancelFunc) *viewerClaim {
	vc := &viewerClaim{cancel: cancel}
	// Held until the old viewer drains, so a third viewer taking over meanwhile
	// waits for the first one too.
	vc.gate.Lock()
	defer vc.gate.Unlock()
	s.mu.Lock()
	old := s.active[id]
	if old != nil {
		old.superseded.Store(true)
		old.cancel()
	} else {
		s.session.MarkAttached(id)
	}
	s.active[id] = vc
	s.mu.Unlock()
	if old != nil {
		old.drain()
	}
	return vc
}

// release detaches only the current viewer, after its running actions finish.
// An older stream's cleanup must not undo the new viewer's attached state.
func (s *Server) release(id string, vc *viewerClaim) {
	vc.ended.Store(true)
	vc.cancel()
	vc.drain()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[id] == vc {
		delete(s.active, id)
		s.session.MarkDetached(id)
	}
}

// withViewer runs one action of this viewer, or returns false once the viewer
// was replaced or ended. A takeover waits for running actions (viewerClaim.drain).
func (s *Server) withViewer(vc *viewerClaim, action func()) bool {
	vc.gate.RLock()
	defer vc.gate.RUnlock()
	if vc.superseded.Load() || vc.ended.Load() {
		return false
	}
	action()
	return true
}
