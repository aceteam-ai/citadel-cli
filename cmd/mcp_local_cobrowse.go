// cmd/mcp_local_cobrowse.go
//
// The local_cobrowse_* MCP tools (aceteam#13503 S3, design section 2.3). They
// mirror the platform's cobrowse_* tools minus node_id, and there is no pin
// argument anywhere: in local mode a secret is only ever entered by the human
// in the local viewer, never through MCP. internal/localcobrowse owns consent,
// limits, the address filter and the single-owner rule; this file only adapts
// JSON arguments and results.
package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsestream"
	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// localCobrowseRuntime owns one process's co-browse service and, once the first
// co-browse call acquires it, the per-user owner lock.
type localCobrowseRuntime struct {
	svc *localcobrowse.Service

	mu       sync.Mutex
	owner    *localcobrowse.Owner
	guard    *localcobrowse.EgressGuard
	viewer   *localviewer.Server
	audit    *localaudit.Log
	auditErr error
	auditDir string
	// ownerDir resolves the local state dir; refusals that happen before the
	// owner (and so the chained log) exists go to the unchained refusal log
	// beside it. Nil disables both.
	ownerDir func() string
	stop     chan struct{}

	// closeOnce runs the teardown once; closed is closed when it has
	// finished, so every caller of close waits for the profiles to be sealed.
	closeOnce sync.Once
	closed    chan struct{}

	// viewerFactory builds the loopback viewer on first need; nil disables it.
	viewerFactory func() (*localviewer.Server, error)
}

// localCobrowseOptions customizes the runtime; zero values are production.
type localCobrowseOptions struct {
	// ownerDir resolves where the owner marker, audit log and viewer token
	// live (localStateDir in production). Resolved only when co-browse is
	// first used.
	ownerDir func() string
	browser  localcobrowse.Browser
	policy   localcobrowse.URLPolicy
	// viewerPorts, onAttention and onEvent are wired by later slices (viewer,
	// audit).
	viewerPorts func() []int
	onAttention func(id, reason string)
	onEvent     func(localcobrowse.Event)
	// viewer enables the loopback viewer (production). openURL overrides the
	// default-browser opener (tests).
	viewer  bool
	openURL func(string) error
	// nodePermissions serves the viewer's Files and Shell toggles for this
	// PC's AceTeam node (citadel-cli#1867 C5); nil hides them.
	nodePermissions *localviewer.NodePermissionHooks
	// auditRetention overrides the audit retention (default 90 days, or
	// CITADEL_LOCAL_AUDIT_RETENTION_DAYS).
	auditRetention time.Duration
	// resolve and dial replace the system resolver and dialer in both the URL
	// policy and the egress guard. They are only set by the citadel_e2e test
	// build (local_e2e_hook.go); the address policy itself is unchanged.
	resolve localcobrowse.Resolver
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
}

// localAuditRetention reads CITADEL_LOCAL_AUDIT_RETENTION_DAYS (1 to 3650).
func localAuditRetention() time.Duration {
	if v := strings.TrimSpace(os.Getenv("CITADEL_LOCAL_AUDIT_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 3650 {
			return time.Duration(n) * 24 * time.Hour
		}
	}
	return localaudit.DefaultRetention
}

// auditRecordFor maps a service event to an audit record. Typed text never
// reaches here: the event carries only its length.
func auditRecordFor(ev localcobrowse.Event) localaudit.Record {
	actor := "agent"
	switch ev.Class {
	case "H":
		actor = "user"
	case "B":
		actor = "citadel" // the browser or Citadel acting on its own
	}
	rules := ""
	if ev.Fingerprint != "" {
		rules = localcobrowse.RuleVersion
	}
	return localaudit.Record{
		Domain:          ev.Domain,
		Fingerprint:     ev.Fingerprint,
		Label:           ev.Label,
		Rules:           rules,
		SessionID:       ev.SessionID,
		Actor:           actor,
		Agent:           ev.Agent,
		IntendedAction:  ev.Action,
		Class:           ev.Class,
		Goal:            ev.Goal,
		URL:             ev.URL,
		Selector:        ev.Selector,
		TextLen:         ev.TextLen,
		Cleared:         ev.Cleared,
		Modifiers:       ev.Modifiers,
		ResultingAction: ev.Outcome,
		PendingSeq:      ev.PendingSeq,
		Error:           ev.Error,
	}
}

// recordEvent appends ev to the audit log. Only the owner writes (one writer
// per chain). A failed write turns co-browse off: Precheck refuses every later
// call, so nothing runs unaudited. Events emitted before the owner exists
// (first-call argument refusals, OwnerError) go to the unchained refusal log
// beside the chain, so they leave a trace (#1585).
func (rt *localCobrowseRuntime) recordEvent(ev localcobrowse.Event) {
	rt.mu.Lock()
	log, ownerDir := rt.audit, rt.ownerDir
	rt.mu.Unlock()
	if log == nil {
		if ownerDir != nil {
			_ = localaudit.AppendRefusal(filepath.Join(ownerDir(), localaudit.DirName), auditRecordFor(ev), time.Now())
		}
		return
	}
	if _, err := log.Append(auditRecordFor(ev)); err != nil {
		rt.mu.Lock()
		if rt.auditErr == nil {
			rt.auditErr = fmt.Errorf("the local audit log in %s cannot be written (%v); co-browse is off until Citadel restarts", log.Dir(), err)
		}
		rt.mu.Unlock()
	}
}

// recordPending appends the pending record for a write about to run. If it
// cannot be written the write is refused and co-browse turns off.
func (rt *localCobrowseRuntime) recordPending(ev localcobrowse.Event) (int64, error) {
	rt.mu.Lock()
	log := rt.audit
	rt.mu.Unlock()
	if log == nil {
		return 0, nil
	}
	rec, err := log.Append(auditRecordFor(ev))
	if err != nil {
		rt.mu.Lock()
		if rt.auditErr == nil {
			rt.auditErr = fmt.Errorf("the local audit log in %s cannot be written (%v); co-browse is off until Citadel restarts. You can still stop or take over sessions in the viewer", log.Dir(), err)
		}
		e := rt.auditErr
		rt.mu.Unlock()
		return 0, e
	}
	return rec.Seq, nil
}

func (rt *localCobrowseRuntime) auditPrecheck() error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.auditErr
}

// errLocalCobrowseNoOwner refuses a real browser without a local state dir:
// the owner lock, the audit log and the egress guard all start from it.
var errLocalCobrowseNoOwner = errors.New("local co-browse needs its local state directory to start the egress guard, so it is refused")

func newLocalCobrowseRuntime(opts localCobrowseOptions) *localCobrowseRuntime {
	rt := &localCobrowseRuntime{stop: make(chan struct{}), closed: make(chan struct{}), ownerDir: opts.ownerDir}
	// Capture only the environment now; resolve the local state path lazily,
	// so constructing a bridge never reads user state or creates a directory.
	uploadEnvironment := os.Getenv("CITADEL_LOCAL_UPLOADS")
	var uploadOnce sync.Once
	var uploadSettings *localcobrowse.UploadSettings
	uploadStatus := func() localcobrowse.UploadStatus {
		uploadOnce.Do(func() {
			var dir string
			if opts.ownerDir != nil {
				dir = opts.ownerDir()
			} else {
				dir = localStateDir()
			}
			uploadSettings = localcobrowse.NewUploadSettings(dir, uploadEnvironment)
		})
		return uploadSettings.Status()
	}
	browser := opts.browser
	var manager *platform.CobrowseSessionManager
	if browser == nil {
		manager = platform.NewCobrowseSessionManager(platform.DefaultCobrowseSessionsBaseDir(), localcobrowse.DefaultMaxSessions)
		browser = manager
	} else if m, ok := browser.(*platform.CobrowseSessionManager); ok {
		manager = m
	}
	viewerPorts, onAttention, viewerNote := opts.viewerPorts, opts.onAttention, ""
	if opts.viewer {
		openURL := opts.openURL
		if openURL == nil {
			openURL = platform.OpenURL
		}
		rt.viewerFactory = func() (*localviewer.Server, error) {
			cfg := localviewer.Config{Service: rt.svc, OpenURL: openURL, MaxSessions: localcobrowse.DefaultMaxSessions, NodePermissions: opts.nodePermissions}
			if opts.ownerDir != nil {
				dir := filepath.Join(opts.ownerDir(), localaudit.DirName)
				cfg.Activity = func(session string, limit int) ([]localaudit.Record, error) {
					return localaudit.Read(dir, localaudit.Filter{SessionID: session, Limit: limit})
				}
			}
			if manager != nil {
				cfg.Stream = cobrowsestream.NewManagerSessionFrom(manager)
			}
			if opts.ownerDir != nil {
				cfg.TokenDir = opts.ownerDir()
			}
			v := localviewer.New(cfg)
			if err := v.Start(); err != nil {
				return nil, err
			}
			return v, nil
		}
		viewerPorts = rt.viewerPorts
		onAttention = rt.attention
		viewerNote = "The Citadel viewer opens in the user's default browser, where they watch, approve and take control. If it is closed, they can run `citadel local viewer`."
	}
	policy := opts.policy
	if policy == nil && opts.resolve != nil {
		policy = localcobrowse.NewURLPolicy(opts.resolve, viewerPorts)
	}
	var profiles localcobrowse.ProfileStore
	if opts.ownerDir != nil {
		profiles = localProfileStore{dir: opts.ownerDir}
	}
	rt.svc = localcobrowse.New(localcobrowse.Config{
		Browser:     browser,
		Uploads:     uploadStatus,
		Profiles:    profiles,
		URLPolicy:   policy,
		ViewerPorts: viewerPorts,
		OnAttention: onAttention,
		OnEvent: func(ev localcobrowse.Event) {
			rt.recordEvent(ev)
			if opts.onEvent != nil {
				opts.onEvent(ev)
			}
		},
		Precheck:     rt.auditPrecheck,
		BeforeAction: rt.recordPending,
		ViewerNote:   viewerNote,
		AcquireOwner: func() error {
			if opts.ownerDir == nil {
				if manager != nil {
					// The egress guard starts with the owner below. A real
					// browser with no owner would run with no guard at all.
					return errLocalCobrowseNoOwner
				}
				return nil
			}
			dir := opts.ownerDir()
			o, err := localcobrowse.AcquireOwner(dir)
			if err != nil {
				return err
			}
			retention := opts.auditRetention
			if retention <= 0 {
				retention = localAuditRetention()
			}
			auditDir := filepath.Join(dir, localaudit.DirName)
			log, err := localaudit.Open(auditDir, retention, nil)
			if err != nil {
				o.Release()
				return fmt.Errorf("co-browse needs its local audit log, which cannot be opened in %s: %w", auditDir, err)
			}
			rt.mu.Lock()
			rt.audit, rt.auditDir = log, auditDir
			rt.mu.Unlock()
			if manager != nil {
				// Every connection of the real browser goes through the
				// egress guard. If it cannot start, co-browse refuses: the
				// URL filter alone does not see redirects or subresources.
				g, gerr := localcobrowse.StartEgressGuard(opts.resolve, opts.dial)
				if gerr != nil {
					// Drop the log before the lock: once released, another
					// process may own (and write) this chain.
					rt.mu.Lock()
					rt.audit = nil
					rt.mu.Unlock()
					o.Release()
					return gerr
				}
				manager.SetLaunchOptions(platform.LaunchOptions{ProxyServer: g.ProxyURL(), EgressGuard: g, Quiet: true})
				rt.mu.Lock()
				rt.guard = g
				rt.mu.Unlock()
			}
			if agent := rt.svc.Agent(); agent != "" {
				o.SetClient(agent)
			}
			rt.mu.Lock()
			rt.owner = o
			rt.mu.Unlock()
			return nil
		},
	})
	if manager != nil {
		manager.EnableLocalMode()
		// A popup or new tab passes the same address filter as navigation;
		// the egress guard still covers its connections.
		manager.EnableTargetTracking(rt.svc.TargetPolicy(), rt.svc.RecordTargetEvent)
	}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-rt.stop:
				return
			case <-t.C:
				rt.svc.ReapIdle()
			}
		}
	}()
	if manager != nil {
		manager.SetFilesAllowed(rt.svc.UploadsAllowed)
	}
	return rt
}

// ensureViewer starts the loopback viewer once.
func (rt *localCobrowseRuntime) ensureViewer() *localviewer.Server {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.viewer != nil || rt.viewerFactory == nil {
		return rt.viewer
	}
	select {
	case <-rt.stop:
		return nil
	default:
	}
	v, err := rt.viewerFactory()
	if err != nil {
		Debug("local viewer failed to start: %v", err)
		return nil
	}
	rt.viewer = v
	return v
}

// attention is the service's OnAttention hook: start the viewer if needed and
// show it to the user.
func (rt *localCobrowseRuntime) attention(id, reason string) {
	if v := rt.ensureViewer(); v != nil {
		v.Attention(id, reason)
	}
}

// viewerPorts reports the viewer's port so the address filter refuses it.
func (rt *localCobrowseRuntime) viewerPorts() []int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.viewer == nil {
		return nil
	}
	return []int{rt.viewer.Port()}
}

// openViewer opens a fresh viewer link (starting the viewer if needed).
func (rt *localCobrowseRuntime) openViewer() error {
	v := rt.ensureViewer()
	if v == nil {
		return fmt.Errorf("the local viewer is not available")
	}
	return v.Open()
}

// setAgent records the MCP client name from initialize.
func (rt *localCobrowseRuntime) setAgent(name string) {
	rt.svc.SetAgent(name)
	rt.mu.Lock()
	o := rt.owner
	rt.mu.Unlock()
	if o != nil {
		o.SetClient(name)
	}
}

// close stops every session and releases the owner lock. It is idempotent and
// every caller waits for the first teardown to finish: a saved-logins session
// is re-sealed during that teardown, so returning early (for example to a
// signal handler about to exit) would leave its plaintext working copy on
// disk and lose its new logins.
func (rt *localCobrowseRuntime) close() {
	rt.closeOnce.Do(func() {
		defer close(rt.closed)
		rt.teardown()
	})
	<-rt.closed
}

func (rt *localCobrowseRuntime) teardown() {
	close(rt.stop)
	if err := rt.svc.Close(); err != nil {
		// stdout is the MCP transport; the warning goes to stderr. A saved
		// profile that could not be sealed or whose decrypted copy could not
		// be removed must not fail silently.
		fmt.Fprintf(os.Stderr, "Citadel local co-browse: a browser session did not shut down cleanly: %v\n", err)
	}
	rt.mu.Lock()
	o, g, v := rt.owner, rt.guard, rt.viewer
	rt.owner, rt.guard, rt.viewer = nil, nil, nil
	rt.mu.Unlock()
	if v != nil {
		v.Close()
	}
	if g != nil {
		g.Close()
	}
	if o != nil {
		o.Release()
	}
}

func jsonText(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// argError marks a call refused for its arguments before it reached the
// service, so the tool wrapper can still audit it.
type argError struct{ error }

func (e argError) Unwrap() error { return e.error }

func decodeArgs(args json.RawMessage, into any) error {
	if len(args) == 0 {
		return nil
	}
	if err := json.Unmarshal(args, into); err != nil {
		return argError{fmt.Errorf("invalid arguments: %w", err)}
	}
	return nil
}

// receivedKeys lists the top-level key names of args, sorted and bounded.
// Never values.
func receivedKeys(args json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return "(none)"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if len(k) > 64 {
			k = k[:64] + "..."
		}
		keys = append(keys, strconv.Quote(k))
	}
	sort.Strings(keys)
	if len(keys) > 32 {
		keys = append(keys[:32], "...")
	}
	return "[" + strings.Join(keys, ", ") + "]"
}

// withReceivedKeys names the keys a refused call actually sent (as received,
// before normalization), so a client that renames arguments is diagnosable.
// Other errors pass through.
func withReceivedKeys(raw json.RawMessage, err error) error {
	var ae argError
	if !errors.As(err, &ae) {
		return err
	}
	return argError{fmt.Errorf("%w; received argument keys: %s", ae.error, receivedKeys(raw))}
}

// argKeyCanon folds a property name or a client's spelling of it to one form,
// so session_id, sessionId, sessionID and session-id compare equal.
func argKeyCanon(k string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(k))
}

// normalizeArgKeys maps top-level argument keys that are another-case spelling
// of a declared property (some MCP clients send camelCase) to the declared
// name. A variant next to the declared name, or two variants of one name, is
// refused rather than guessed. Unknown keys and non-object arguments pass
// through for decodeArgs to handle. Values are never inspected.
func normalizeArgKeys(args json.RawMessage, declared map[string]any) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if len(args) == 0 || json.Unmarshal(args, &m) != nil || m == nil {
		return args, nil
	}
	byCanon := make(map[string]string, len(declared))
	for name := range declared {
		byCanon[argKeyCanon(name)] = name
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]json.RawMessage, len(m))
	changed := false
	for _, k := range keys {
		// encoding/json folds struct-tag matches with Unicode simple folding
		// (long s, Kelvin sign), which argKeyCanon does not see. Refuse any
		// non-ASCII key so no spelling can slip past the duplicate check.
		for i := 0; i < len(k); i++ {
			if k[i] >= 0x80 {
				return nil, argError{fmt.Errorf("argument key %s contains non-ASCII characters", strconv.QuoteToASCII(truncKey(k)))}
			}
		}
		name := k
		if d, ok := byCanon[argKeyCanon(k)]; ok && d != k {
			name, changed = d, true
		}
		if _, dup := out[name]; dup {
			return nil, argError{fmt.Errorf("duplicate argument %q (sent more than once under different spellings)", name)}
		}
		out[name] = m[k]
	}
	if !changed {
		return args, nil
	}
	b, err := json.Marshal(out)
	if err != nil {
		return args, nil
	}
	return b, nil
}

// normalizeLocalArgs is normalizeArgKeys plus the session alias: tools declare
// "cobrowse_session" (some clients drop an argument named session_id), and
// session_id and its spelling variants are still accepted. The result always
// carries the id under session_id, which the handlers decode. Both names with
// different values are refused.
func normalizeLocalArgs(args json.RawMessage, declared map[string]any) (json.RawMessage, error) {
	if _, ok := declared["cobrowse_session"]; !ok {
		return normalizeArgKeys(args, declared)
	}
	decl := make(map[string]any, len(declared)+1)
	for k, v := range declared {
		decl[k] = v
	}
	decl["session_id"] = nil
	args, err := normalizeArgKeys(args, decl)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if len(args) == 0 || json.Unmarshal(args, &m) != nil || m == nil {
		return args, nil
	}
	cs, hasC := m["cobrowse_session"]
	sid, hasS := m["session_id"]
	if !hasC {
		return args, nil
	}
	if hasS && !sameSessionValue(cs, sid) {
		return nil, argError{fmt.Errorf("'cobrowse_session' and 'session_id' were both sent with different values; send only cobrowse_session")}
	}
	m["session_id"] = cs
	delete(m, "cobrowse_session")
	return json.Marshal(m)
}

func sameSessionValue(a, b json.RawMessage) bool {
	var x, y string
	if json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil {
		return strings.TrimSpace(x) == strings.TrimSpace(y)
	}
	return string(a) == string(b)
}

func truncKey(k string) string {
	if len(k) > 64 {
		return k[:64]
	}
	return k
}

func requireSession(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", argError{fmt.Errorf("'cobrowse_session' is required (the session id returned by local_cobrowse_start; 'session_id' is accepted as an alias)")}
	}
	return id, nil
}

// recordArgRefusal audits a call refused for its arguments.
func recordArgRefusal(s *localcobrowse.Service, tool string, args json.RawMessage, err error) {
	var ae argError
	if !errors.As(err, &ae) {
		return
	}
	var in struct {
		SessionID    string `json:"session_id"`
		CobrowseSess string `json:"cobrowse_session"`
	}
	if norm, nerr := normalizeLocalArgs(args, map[string]any{"cobrowse_session": nil}); nerr == nil {
		args = norm
	}
	_ = json.Unmarshal(args, &in)
	id := strings.TrimSpace(in.CobrowseSess)
	if id == "" {
		id = strings.TrimSpace(in.SessionID)
	}
	s.RecordRefusal(id, strings.TrimPrefix(tool, "local_cobrowse_"), "", err)
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}
func numProp(desc string) map[string]any {
	return map[string]any{"type": "number", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func objSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

const (
	descSession = "The co-browse session id returned by local_cobrowse_start."
	descGoal    = "Optional short description of what you are trying to do, recorded in the local audit log."
)

// newLocalCobrowseTools builds the local_cobrowse_* tools. A nil runtime yields
// tools that explain co-browse is unavailable in this process.
func newLocalCobrowseTools(rt *localCobrowseRuntime) []localMCPTool {
	svc := func() (*localcobrowse.Service, error) {
		if rt == nil || rt.svc == nil {
			return nil, fmt.Errorf("local co-browse is not available in this Citadel process")
		}
		return rt.svc, nil
	}
	writeTool := func(name, desc string, props map[string]any, required []string,
		do func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error)) localMCPTool {
		return localMCPTool{
			Name: name, Description: desc, InputSchema: objSchema(props, required...), Async: true,
			Call: func(ctx context.Context, args json.RawMessage) (string, error) {
				s, err := svc()
				if err != nil {
					return "", err
				}
				raw := args
				var v any
				args, err = normalizeLocalArgs(raw, props)
				if err == nil {
					v, err = do(ctx, s, args)
				}
				if err != nil {
					err = withReceivedKeys(raw, err)
					recordArgRefusal(s, name, raw, err)
					return "", err
				}
				return jsonText(v)
			},
		}
	}

	screenshotProps := map[string]any{"cobrowse_session": strProp(descSession), "goal": strProp(descGoal)}
	writeNote := " A WRITE: needs the user's approval for the site (its registrable domain) in the Citadel viewer. Without it the call returns approval_required; then call local_cobrowse_wait with until=approved. Anything that sends, posts, submits, pays or deletes (a Send or Post button, Enter in a message or form field, an unlabeled or unidentifiable target) needs the user's approval every time, whatever was approved: the call returns commit_approval_required; call local_cobrowse_wait with until=commit, then repeat the same call. Refused while the user has control."
	readNote := " A READ: no approval needed. Refused while the user has control, so you never see what they type."

	type clickArgs struct {
		SessionID string   `json:"session_id"`
		Selector  string   `json:"selector"`
		X         *float64 `json:"x"`
		Y         *float64 `json:"y"`
		Goal      string   `json:"goal"`
	}
	type scrollArgs struct {
		clickArgs
		DeltaX float64 `json:"delta_x"`
		DeltaY float64 `json:"delta_y"`
	}

	return []localMCPTool{
		writeTool("local_cobrowse_start",
			"Start a browser session on THIS computer (Citadel local mode). The browser runs headless and the user watches and takes over in the local Citadel viewer. Opening the start URL needs no approval; later navigate/click/type do. Private, local and non-web addresses are refused. At most 2 sessions at once; a session ends on local_cobrowse_stop, when this MCP server exits, or after 8 hours without activity.",
			map[string]any{
				"url":     strProp("Optional http(s) URL to open on launch."),
				"goal":    strProp(descGoal),
				"profile": strProp("Optional saved-logins profile name (1 to 64 lowercase letters, digits or dashes, e.g. \"default\"). Omit for a throwaway session that starts logged out. With a profile the session starts locked: the user unlocks it with their passphrase in the Citadel viewer (you never see it), so call local_cobrowse_wait with until=unlocked. Logins are encrypted on this computer and kept for next time."),
			}, nil,
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct{ URL, Goal, Profile string }
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				return s.Start(ctx, in.URL, in.Goal, in.Profile)
			}),
		writeTool("local_cobrowse_status",
			"Show local co-browse sessions: state, who is driving, URL, approval state and expiry, a pending handoff, and the lifetime policy. Omit cobrowse_session to list all.",
			map[string]any{"cobrowse_session": strProp("Optional co-browse session id.")}, nil,
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID string `json:"session_id"`
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				views, err := s.Status(ctx, strings.TrimSpace(in.SessionID))
				if err != nil {
					return nil, err
				}
				return map[string]any{"sessions": views, "agent": s.Agent(), "host": platform.CobrowseHostInfo()}, nil
			}),
		writeTool("local_cobrowse_navigate", "Open a URL in a local session."+writeNote,
			map[string]any{"cobrowse_session": strProp(descSession), "url": strProp("The http(s) URL to open."), "goal": strProp(descGoal)},
			[]string{"cobrowse_session", "url"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID string `json:"session_id"`
					URL, Goal string
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return s.Navigate(ctx, id, in.URL, in.Goal)
			}),
		writeTool("local_cobrowse_click", "Click an element by CSS selector, or a viewport point by x and y. Returns dispatched, settled and navigated; a slow page after the click is not a failure, so do not repeat a dispatched click."+writeNote,
			map[string]any{"cobrowse_session": strProp(descSession), "selector": strProp("CSS selector; wins over x/y."),
				"x": numProp("Viewport X in CSS pixels (with y)."), "y": numProp("Viewport Y in CSS pixels (with x)."), "goal": strProp(descGoal)},
			[]string{"cobrowse_session"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in clickArgs
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				if in.Selector == "" && (in.X == nil || in.Y == nil) {
					return nil, argError{fmt.Errorf("click requires 'selector' or both 'x' and 'y'")}
				}
				return partialActionResult(s.Click(ctx, id, in.Selector, in.X, in.Y, in.Goal))
			}),
		writeTool("local_cobrowse_type", "Type text into a field. Without selector, inserts into the focused field (click it first). With selector, focuses that field, which must be an input, textarea or contenteditable; clear replaces its whole content, and empty text with clear deletes it. A selector target that is hidden, a password or one-time-code field, or not editable is refused. Only the text length is recorded. Never use this for passwords: hand off to the user instead."+writeNote,
			map[string]any{"cobrowse_session": strProp(descSession),
				"text":     strProp("Text to insert. With clear, it replaces the field's content; empty deletes the content."),
				"selector": strProp("Optional CSS selector of the field to type into, instead of the focused element."),
				"clear":    boolProp("Select the target's whole content first, so text replaces it (or empty text deletes it)."),
				"goal":     strProp(descGoal)},
			[]string{"cobrowse_session"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID            string `json:"session_id"`
					Text, Selector, Goal string
					Clear                bool
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return partialActionResult(s.TypeWith(ctx, id, in.Text, in.Selector, in.Clear, in.Goal))
			}),
		writeTool("local_cobrowse_select", "Choose an option in a native select element by value or label."+writeNote,
			map[string]any{"cobrowse_session": strProp(descSession), "selector": strProp("CSS selector of the select element."),
				"value": strProp("Option value."), "label": strProp("Option label, used when value is empty."), "goal": strProp(descGoal)},
			[]string{"cobrowse_session", "selector"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID                    string `json:"session_id"`
					Selector, Value, Label, Goal string
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return s.Select(ctx, id, in.Selector, in.Value, in.Label, in.Goal)
			}),
		writeTool("local_cobrowse_key", "Press one key: Enter, Tab, Escape, Backspace, Delete, arrows, Home, End, PageUp, PageDown, a letter, digit or space, optionally with modifiers (CDP bitmask: Alt=1, Ctrl=2, Meta=4, Shift=8). Allowed chords: Shift with a printable key, an arrow, Home, End, PageUp, PageDown, Tab, Enter or Backspace; Ctrl or Meta with A; Ctrl with an arrow, Home, End, Backspace or Delete. Anything else, including Alt, undo, redo and clipboard chords, is refused before any action."+writeNote,
			map[string]any{"cobrowse_session": strProp(descSession), "key": strProp("The key name."),
				"modifiers": numProp("Optional CDP modifier bitmask (0 to 15): Alt=1, Ctrl=2, Meta=4, Shift=8."), "goal": strProp(descGoal)},
			[]string{"cobrowse_session", "key"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID string `json:"session_id"`
					Key, Goal string
					Modifiers int
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return partialActionResult(s.KeyWith(ctx, id, in.Key, in.Modifiers, in.Goal))
			}),
		writeTool("local_cobrowse_scroll", "Scroll with the mouse wheel at an element or viewport point."+writeNote,
			map[string]any{"cobrowse_session": strProp(descSession), "selector": strProp("CSS selector; wins over x/y."),
				"x": numProp("Viewport X."), "y": numProp("Viewport Y."),
				"delta_x": numProp("Horizontal scroll in pixels."), "delta_y": numProp("Vertical scroll in pixels (positive scrolls down)."), "goal": strProp(descGoal)},
			[]string{"cobrowse_session"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in scrollArgs
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return partialActionResult(s.Scroll(ctx, id, in.Selector, in.X, in.Y, in.DeltaX, in.DeltaY, in.Goal))
			}),
		writeTool("local_cobrowse_extract", "Read an element's text (bounded; truncated is true when cut) and optional attributes. The value of a password field is never returned."+readNote,
			map[string]any{"cobrowse_session": strProp(descSession), "selector": strProp("CSS selector."),
				"attrs":     strProp("Optional comma-separated attribute names, e.g. \"href,id\"."),
				"max_chars": numProp(fmt.Sprintf("Maximum text characters (default %d, at most %d).", localcobrowse.DefaultExtractChars, localcobrowse.MaxExtractChars)),
				"goal":      strProp(descGoal)},
			[]string{"cobrowse_session", "selector"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID string  `json:"session_id"`
					Selector  string  `json:"selector"`
					Attrs     string  `json:"attrs"`
					MaxChars  float64 `json:"max_chars"`
					Goal      string  `json:"goal"`
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				var attrs []string
				for _, a := range strings.Split(in.Attrs, ",") {
					if a = strings.TrimSpace(a); a != "" {
						attrs = append(attrs, a)
					}
				}
				res, err := s.Extract(ctx, id, in.Selector, attrs, int(in.MaxChars), in.Goal)
				if err != nil {
					return nil, err
				}
				return map[string]any{"text": res.Text, "attrs": res.Attrs, "truncated": res.Truncated}, nil
			}),
		{
			Name:        "local_cobrowse_screenshot",
			Description: "Capture the session's current viewport as a PNG image." + readNote,
			InputSchema: objSchema(screenshotProps, "cobrowse_session"),
			Async:       true,
			CallContent: func(ctx context.Context, args json.RawMessage) ([]map[string]any, error) {
				s, err := svc()
				if err != nil {
					return nil, err
				}
				var in struct {
					SessionID string `json:"session_id"`
					Goal      string `json:"goal"`
				}
				raw := args
				args, err = normalizeLocalArgs(raw, screenshotProps)
				if err == nil {
					err = decodeArgs(args, &in)
				}
				if err != nil {
					err = withReceivedKeys(raw, err)
					recordArgRefusal(s, "local_cobrowse_screenshot", raw, err)
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					err = withReceivedKeys(raw, err)
					recordArgRefusal(s, "local_cobrowse_screenshot", raw, err)
					return nil, err
				}
				png, err := s.Screenshot(ctx, id, in.Goal)
				if err != nil {
					return nil, err
				}
				return []map[string]any{{"type": "image", "data": png, "mimeType": "image/png"}}, nil
			},
		},
		writeTool("local_cobrowse_handoff", "Hand the browser to the user, for example to log in or pay. The viewer shows them a one-line message from reason. Every browser action of yours is refused until they press Hand back; call local_cobrowse_wait with until=resumed.",
			map[string]any{"cobrowse_session": strProp(descSession), "reason": strProp("Short instruction shown to the user, e.g. \"log in, then hand back\"."), "goal": strProp(descGoal)},
			[]string{"cobrowse_session"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID    string `json:"session_id"`
					Reason, Goal string
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return s.Handoff(ctx, id, in.Reason, in.Goal)
			}),
		writeTool("local_cobrowse_resume", "Confirm the browser is back with you. Only the user can hand control back (Hand back to agent in the viewer); while they have control this is refused, so call local_cobrowse_wait with until=resumed instead.",
			map[string]any{"cobrowse_session": strProp(descSession)}, []string{"cobrowse_session"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID string `json:"session_id"`
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return s.Resume(ctx, id)
			}),
		writeTool("local_cobrowse_stop", "End a session. A throwaway session's cookies and logins are deleted; a saved-logins profile is encrypted again and kept.",
			map[string]any{"cobrowse_session": strProp(descSession)}, []string{"cobrowse_session"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID string `json:"session_id"`
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				if err := s.Stop(ctx, id); err != nil {
					return nil, err
				}
				return map[string]any{"session_id": id, "stopped": true}, nil
			}),
		writeTool("local_cobrowse_wait", "Wait for the user: until=approved (they approved AI actions on the site), until=commit (they answered a send/post/submit/pay request; approved means repeat the same call, denied is final), until=resumed (they handed control back) or until=unlocked (they unlocked a saved-logins profile; a detail says if they chose a throwaway session instead). Returns within timeout_seconds (at most 50). If still_waiting is true, call again; denied or revoked are final answers.",
			map[string]any{"cobrowse_session": strProp(descSession),
				"until":           map[string]any{"type": "string", "enum": []string{"approved", "resumed", "unlocked", "commit"}},
				"timeout_seconds": numProp("Seconds to wait, at most 50 (default 50).")},
			[]string{"cobrowse_session", "until"},
			func(ctx context.Context, s *localcobrowse.Service, args json.RawMessage) (any, error) {
				var in struct {
					SessionID string  `json:"session_id"`
					Until     string  `json:"until"`
					Timeout   float64 `json:"timeout_seconds"`
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				id, err := requireSession(in.SessionID)
				if err != nil {
					return nil, err
				}
				return s.Wait(ctx, id, in.Until, time.Duration(in.Timeout*float64(time.Second)))
			}),
	}
}

// closeOnSignal waits for the first signal on sigs, closes rt (which waits
// for any teardown already running, such as the deferred close after stdin
// EOF) and then exits. Later signals are absorbed while it closes, so a
// second Ctrl-C or SIGTERM cannot cut a profile seal short.
func closeOnSignal(rt *localCobrowseRuntime, sigs <-chan os.Signal, exit func(int)) {
	<-sigs
	rt.close()
	exit(0)
}

// handleLocalCobrowseSignals stops every co-browse session, re-sealing saved
// logins, before the process exits on SIGINT or SIGTERM. Both MCP entry
// points that host local co-browse install it.
func handleLocalCobrowseSignals(rt *localCobrowseRuntime) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go closeOnSignal(rt, sigs, os.Exit)
}

// partialToolError is the error a partly done write returns: the failure text
// first, then the structured result (done=false, effects), so the MCP result is
// isError with the details attached. It is never a plain success.
type partialToolError struct {
	err    error
	result []byte
}

func (e *partialToolError) Error() string { return e.err.Error() + "\nresult: " + string(e.result) }
func (e *partialToolError) Unwrap() error { return e.err }

// partialActionResult attaches the structured effects of a write that hit its
// deadline or failed after it may have acted to the tool ERROR. Refusals stay
// exactly as they were. The failure was already audited.
func partialActionResult(res localcobrowse.ActionResult, err error) (any, error) {
	if err == nil || res.Done == nil || *res.Done {
		return res, err
	}
	if errors.Is(err, platform.ErrTargetChanged) || errors.Is(err, platform.ErrPageRefused) {
		return nil, err
	}
	b, merr := json.Marshal(res)
	if merr != nil {
		return nil, err
	}
	return nil, &partialToolError{err: err, result: b}
}
