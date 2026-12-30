// Package laneop implements LANE_OPERATION against a tmux pane: a bounded,
// scrubbed capture and a guarded, once-per-offer paste-and-submit. All tmux
// access goes through the Exec seam, and every send is recorded in a durable
// node-local ledger before anything is typed.
package laneop

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/trust"
)

const (
	MaxCaptureBytes = 8192
	MaxMessageBytes = 4096
	// HumanActivityWindow is how recent a key press on an attached client
	// must be for a send to refuse with human_driving.
	HumanActivityWindow = 60 * time.Second
	// DefaultSettle is the pause after the paste and after Enter before the
	// screen is read back.
	DefaultSettle = 400 * time.Millisecond
)

// Refusal reasons. The screen and human reasons are #1657's names.
const (
	ReasonHumanPromptOpen   = "human_prompt_open"
	ReasonHumanDraftPending = "human_draft_pending"
	ReasonHumanDriving      = "human_driving"
	ReasonHarnessBusy       = "harness_busy"
	ReasonUnknownScreen     = "unknown_screen"
	ReasonPaneNotFound      = "pane_not_found"
	ReasonOfferMismatch     = "offer_mismatch"
	ReasonLedgerFull        = "offer_ledger_full"
	ReasonTmuxUnavailable   = "tmux_unavailable"
	// ReasonHarnessSendUnsupported refuses a send to a harness that has no
	// reviewed screen recognizer. Capture is unaffected.
	ReasonHarnessSendUnsupported = "harness_send_unsupported"
	// ReasonHarnessUnverified refuses a send whose bound process the node
	// cannot positively identify as one harness kind.
	ReasonHarnessUnverified = "harness_unverified"
	// ReasonMultilineUnsupported refuses a message containing LF. tmux wraps
	// a paste in bracketed-paste markers only when the pane's application
	// asked for them, and the node cannot read that mode, so a raw LF could
	// submit early in a harness that did not.
	ReasonMultilineUnsupported = "multiline_unsupported"
)

// sendableHarnesses are the harness kinds whose screens ReadScreen has been
// reviewed against. A kind joins this set only together with reviewed fixtures
// in screen_test.go; until then a send to it refuses before anything is typed.
// Qwen Code and opencode are deliberately absent (see docs/lane-binding.md).
var sendableHarnesses = map[string]bool{"codex": true, "claude-code": true}

// Server-side value patterns (aceteam utils/shell_dispatch.py), rechecked here.
var (
	PanePattern   = regexp.MustCompile(`^%[0-9]{1,12}$`)
	LanePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	OfferPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	sessionIDExpr = regexp.MustCompile(`^\$[0-9]{1,12}$`)
	panePIDExpr   = regexp.MustCompile(`^[1-9][0-9]{0,11}$`)
	activityExpr  = regexp.MustCompile(`^[0-9]{1,12}$`)
)

// Refusal is a definite non-action with a stable reason.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return "lane operation refused: " + r.Reason }

// Service runs lane operations. Exec and Ledger are required; the rest have
// production defaults.
type Service struct {
	Exec   Exec
	Ledger *Ledger
	// BoundProcess rechecks the node-attested tmux server and harness
	// incarnation for capture and before every send mutation.
	BoundProcess func(context.Context, string, BoundIdentity) bool
	// IncumbentDead returns true only for a definitively ended prior harness.
	IncumbentDead func(BoundIdentity) bool
	// HarnessInTree verifies that a live harness process descends from the
	// pane's process. Production uses the operating system process table.
	HarnessInTree func(context.Context, int, string) bool
	// HarnessKind names which supported harness the bound process is, read
	// from the node's own process table and pinned installs, never from the
	// job payload. It returns "" when the process cannot be positively
	// identified, and a send then refuses. A nil hook identifies nothing.
	HarnessKind func(context.Context, BoundIdentity) string
	Now         func() time.Time
	Settle      time.Duration
	Sleep       func(context.Context, time.Duration) error
	// Audit receives one line per send: lane, pane, offer and outcome only.
	Audit func(format string, args ...any)
	// sendMu serializes callers of this Service. A separate OS pane lock below
	// also covers other worker processes sharing this user's tmux server.
	sendMu sync.Mutex
}

// BindingProof is returned only after the node verifies the live pane and
// finds the declared harness in its process tree.
type BindingProof struct {
	PanePID   string
	SessionID string
}

// harnessExecutables is the one list of lane harnesses a binding can name and
// the executable names each is pinned from on the worker's PATH. Qwen Code is
// the registry entry "qwen" (internal/harnessregistry, binary "qwen"; the npm
// package @qwen-code/qwen-code installs a node script). A harness is only
// recognized as a process by the same pinned-inode check as the others, so
// adding a name here never loosens an existing kind. TestHarnessKindsMatchRegistry
// pins the Qwen and opencode names to the registry.
//
// opencode is the registry entry "opencode" (binary "opencode"). A release
// installs it in one of two shapes, and both already pin correctly: the native
// executable itself (a curl or Homebrew install, or the npm package after its
// postinstall hard-links the native binary into place), or a node launcher
// script that spawns the native binary (the opencode-ai 1.x bin/opencode and
// the 2.x opencode.cjs). The second shape is the pinned node binary running
// that exact script, the existing interpreter rule. The native child of a
// launcher is never the identified process.
var harnessExecutables = map[string][]string{
	"codex":       {"codex"},
	"claude-code": {"claude", "claude-code"},
	"qwen":        {"qwen"},
	"opencode":    {"opencode"},
}

// supportedHarness reports whether a binding may name this harness.
func supportedHarness(harness string) bool {
	_, ok := harnessExecutables[harness]
	return ok
}

type BoundIdentity struct {
	TmuxServerPID string
	HarnessPID    string
	HarnessStart  string
}

// VerifyBinding derives the durable pane identity from tmux. The caller may
// choose a pane id but cannot supply the PID or session identity stored by the
// server. A second tmux read fences pane replacement during the process scan.
func (s *Service) VerifyBinding(ctx context.Context, paneID, harness string) (BindingProof, error) {
	if !supportedHarness(harness) {
		return BindingProof{}, &Refusal{Reason: "invalid_harness"}
	}
	p, err := s.resolvePane(ctx, paneID)
	if err != nil {
		return BindingProof{}, err
	}
	raw, err := s.Exec(ctx, nil, "display-message", "-p", "-t", p.id, "#{pane_pid}")
	if err != nil {
		return BindingProof{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	pidText := strings.TrimSuffix(string(raw), "\n")
	if !panePIDExpr.MatchString(pidText) || p.dead {
		return BindingProof{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil {
		return BindingProof{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	checker := s.HarnessInTree
	if checker == nil {
		return BindingProof{}, &Refusal{Reason: "harness_mismatch"}
	}
	if !checker(ctx, pid, harness) {
		return BindingProof{}, &Refusal{Reason: "harness_mismatch"}
	}
	again, err := s.resolvePane(ctx, paneID)
	if err != nil || again.session != p.session || !s.matchesBinding(ctx, again, pidText, p.session) {
		return BindingProof{}, &Refusal{Reason: "binding_mismatch"}
	}
	return BindingProof{PanePID: pidText, SessionID: p.session}, nil
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) settle(ctx context.Context) error {
	d := s.Settle
	if d < 0 {
		d = 0
	}
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	if d == 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type pane struct {
	id       string
	session  string
	dead     bool
	inMode   bool
	inputOff bool
	synced   bool
	managed  bool
}

// matchesBinding checks the process and session recorded when the pane was
// bound. A pane id alone is reusable after a tmux restart.
func (s *Service) matchesBinding(ctx context.Context, p pane, pid, session string, identity ...BoundIdentity) bool {
	if !ValidPaneBinding(pid, session) || p.session != session {
		return false
	}
	raw, err := s.Exec(ctx, nil, "display-message", "-p", "-t", p.id, "#{pane_pid}")
	if err != nil || strings.TrimSuffix(string(raw), "\n") != pid {
		return false
	}
	if len(identity) == 0 {
		return true
	}
	return len(identity) == 1 && s.BoundProcess != nil && s.BoundProcess(ctx, pid, identity[0])
}

func (s *Service) matchesBound(ctx context.Context, p pane, pid, session string, identity *BoundIdentity) bool {
	if identity == nil {
		return s.matchesBinding(ctx, p, pid, session)
	}
	return s.matchesBinding(ctx, p, pid, session, *identity)
}

// ValidPaneBinding checks the canonical tmux fields supplied by the server.
func ValidPaneBinding(pid, session string) bool {
	return panePIDExpr.MatchString(pid) && sessionIDExpr.MatchString(session)
}

const paneFormat = "#{pane_id}|#{session_id}|#{pane_dead}|#{pane_in_mode}|#{pane_input_off}|#{pane_synchronized}|#{?#{@citadel_managed},1,0}"

// resolvePane accepts only a pane listed by this user's own tmux server, by
// exact id, and never a Citadel-managed (human web terminal) session.
func (s *Service) resolvePane(ctx context.Context, id string) (pane, error) {
	if !PanePattern.MatchString(id) || s.Exec == nil {
		return pane{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	listed, err := s.Exec(ctx, nil, "list-panes", "-a", "-F", "#{pane_id}")
	if err != nil {
		return pane{}, &Refusal{Reason: ReasonTmuxUnavailable}
	}
	found := false
	for _, line := range strings.Split(strings.TrimSuffix(string(listed), "\n"), "\n") {
		if line == id {
			found = true
		}
	}
	if !found {
		return pane{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	raw, err := s.Exec(ctx, nil, "display-message", "-p", "-t", id, paneFormat)
	if err != nil {
		return pane{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	fields := strings.Split(strings.TrimSuffix(string(raw), "\n"), "|")
	if len(fields) != 7 || fields[0] != id || !sessionIDExpr.MatchString(fields[1]) {
		return pane{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	flags := make([]bool, 5)
	for i, value := range fields[2:] {
		switch value {
		case "0":
		case "1":
			flags[i] = true
		default:
			return pane{}, &Refusal{Reason: ReasonPaneNotFound}
		}
	}
	p := pane{id: id, session: fields[1], dead: flags[0], inMode: flags[1], inputOff: flags[2], synced: flags[3], managed: flags[4]}
	if p.managed {
		return pane{}, &Refusal{Reason: ReasonPaneNotFound}
	}
	return p, nil
}

func (s *Service) captureText(ctx context.Context, p pane) (string, error) {
	raw, err := s.Exec(ctx, nil, "capture-pane", "-p", "-J", "-t", p.id)
	if err != nil || !utf8.Valid(raw) {
		return "", &Refusal{Reason: ReasonTmuxUnavailable}
	}
	return string(raw), nil
}

// captureWithHistory reads the visible screen plus all available history,
// wrapped lines joined, for scrubbing only. Reading from the start of history
// keeps a credential wrapped across more than a few rows whole for the
// detector. Its text is never returned unscrubbed and its history lines are
// never returned at all.
func (s *Service) captureWithHistory(ctx context.Context, p pane) (string, error) {
	raw, err := s.Exec(ctx, nil, "capture-pane", "-p", "-J", "-S", "-", "-t", p.id)
	if err != nil || !utf8.Valid(raw) {
		return "", &Refusal{Reason: ReasonTmuxUnavailable}
	}
	return string(raw), nil
}

func lineCount(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(text, "\n") + 1
}

// scrubVisible scrubs extended (history plus screen) as a whole and returns
// only the part of it that visible (the screen alone) shows: its last lines,
// and of the top one only the visible suffix when the screen starts inside a
// wrapped line. A redaction that starts above the cut is kept as one
// [REDACTED] marker at the start of the result, so a secret wrapped across the
// top edge is never partly exposed. When the two reads disagree (the screen
// changed between them), no bytes from the earlier capture are returned; the
// visible screen is scrubbed on its own instead.
func scrubVisible(extended, visible string, extra ...string) string {
	if visible == "" {
		return ""
	}
	visibleLines := strings.Split(visible, "\n")
	extendedLines := strings.Split(extended, "\n")
	offset := len(extendedLines) - len(visibleLines)
	if offset < 0 {
		return scrubText(visible, extra...)
	}
	for i := 1; i < len(visibleLines); i++ {
		if visibleLines[i] != extendedLines[offset+i] {
			return scrubText(visible, extra...)
		}
	}
	top := visibleLines[0]
	first := extendedLines[offset]
	cut := 0
	for i := 0; i < offset; i++ {
		cut += len(extendedLines[i]) + 1
	}
	if offset > 0 && top == "" {
		return scrubText(visible, extra...)
	}
	if top != first && (top == "" || len(first) < len(top) || !strings.HasSuffix(first, top)) {
		return scrubText(visible, extra...)
	}
	cut += len(first) - len(top)
	return scrubFrom(extended, cut, redactionSpans(extended, extra...))
}

// latestActivity is the newest key-press time of any client attached to the
// pane's session, or zero when none is attached.
func (s *Service) latestActivity(ctx context.Context, p pane) (time.Time, error) {
	raw, err := s.Exec(ctx, nil, "list-clients", "-t", p.session, "-F", "#{client_activity}")
	if err != nil {
		return time.Time{}, err
	}
	var latest int64
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if line == "" {
			continue
		}
		if !activityExpr.MatchString(line) {
			return time.Time{}, ErrTmuxUnavailable
		}
		v, _ := strconv.ParseInt(line, 10, 64)
		if v > latest {
			latest = v
		}
	}
	if latest == 0 {
		return time.Time{}, nil
	}
	return time.Unix(latest, 0), nil
}

// CaptureResult is the capture wire result (aceteam PR #13047).
type CaptureResult struct {
	Tail       string
	CapturedAt string
	Busy       *bool
	Evidence   string
}

// Map is the job output for a capture.
func (r CaptureResult) Map() map[string]any {
	out := map[string]any{"tail": r.Tail, "captured_at": r.CapturedAt, "busy_evidence": r.Evidence, "pane_busy": nil}
	if r.Busy != nil {
		out["pane_busy"] = *r.Busy
	}
	return out
}

// Capture returns at most maxBytes of the pane's visible screen, ending at its
// last line. Secrets are scrubbed over the whole capture before it is cut, so
// a cut can only drop text, never expose part of a credential. extra holds
// literal values that must also never leave the node (the job's passcode).
func (s *Service) Capture(ctx context.Context, paneID string, maxBytes int, extra ...string) (CaptureResult, error) {
	return s.capture(ctx, paneID, maxBytes, "", "", nil, extra...)
}

// CaptureBound refuses a pane whose live process or session differs from the
// binding carried by the server's lane operation job.
func (s *Service) CaptureBound(ctx context.Context, paneID string, maxBytes int, panePID, sessionID string, extra ...string) (CaptureResult, error) {
	if !ValidPaneBinding(panePID, sessionID) {
		return CaptureResult{}, &Refusal{Reason: "binding_mismatch"}
	}
	return s.capture(ctx, paneID, maxBytes, panePID, sessionID, nil, extra...)
}

func (s *Service) CaptureAttested(ctx context.Context, paneID string, maxBytes int, panePID, sessionID string, identity BoundIdentity, extra ...string) (CaptureResult, error) {
	if !ValidPaneBinding(panePID, sessionID) {
		return CaptureResult{}, &Refusal{Reason: "binding_mismatch"}
	}
	return s.capture(ctx, paneID, maxBytes, panePID, sessionID, &identity, extra...)
}

// VerifyBound refuses unless the pane named by a lane job still carries the
// recorded tmux session, pane process, tmux server and harness incarnation. It
// reads nothing from the pane. Callers recheck it after any read they gate, so
// a binding that changed mid-call discards the result.
func (s *Service) VerifyBound(ctx context.Context, paneID, panePID, sessionID string, identity BoundIdentity) error {
	if !ValidPaneBinding(panePID, sessionID) {
		return &Refusal{Reason: "binding_mismatch"}
	}
	p, err := s.resolvePane(ctx, paneID)
	if err != nil {
		return err
	}
	if !s.matchesBound(ctx, p, panePID, sessionID, &identity) {
		return &Refusal{Reason: "binding_mismatch"}
	}
	return nil
}

func (s *Service) capture(ctx context.Context, paneID string, maxBytes int, panePID, sessionID string, identity *BoundIdentity, extra ...string) (CaptureResult, error) {
	if maxBytes <= 0 || maxBytes > MaxCaptureBytes {
		return CaptureResult{}, &Refusal{Reason: "invalid_bound"}
	}
	p, err := s.resolvePane(ctx, paneID)
	if err != nil {
		return CaptureResult{}, err
	}
	if panePID != "" || sessionID != "" {
		if !s.matchesBound(ctx, p, panePID, sessionID, identity) {
			return CaptureResult{}, &Refusal{Reason: "binding_mismatch"}
		}
	}
	extended, err := s.captureWithHistory(ctx, p)
	if err != nil {
		return CaptureResult{}, err
	}
	text, err := s.captureText(ctx, p)
	if err != nil {
		return CaptureResult{}, err
	}
	if identity != nil && !s.matchesBound(ctx, p, panePID, sessionID, identity) {
		return CaptureResult{}, &Refusal{Reason: "binding_mismatch"}
	}
	capturedAt := s.now().UTC().Format(time.RFC3339)
	text = trimScreen(text)
	// The visible capture decides only how many lines are returned; every
	// returned byte comes from the scrubbed capture that includes history.
	scrubbed := scrubVisible(trimScreen(extended), text, extra...)
	tail := Scrub(tailBytes(scrubbed, maxBytes), extra...)
	result := CaptureResult{Tail: tailBytes(tail, maxBytes), CapturedAt: capturedAt, Evidence: "none"}
	screen := ReadScreen(text)
	if !p.dead && !p.inMode {
		switch {
		case screen.Busy:
			busy := true
			result.Busy, result.Evidence = &busy, "activity_recent"
		case screen.Kind == ScreenPrompt:
			busy := false
			result.Busy, result.Evidence = &busy, "prompt_visible"
		}
	}
	return result, nil
}

func trimScreen(text string) string {
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// tailBytes returns the longest suffix of s that is at most n bytes and starts
// on a rune boundary.
func tailBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := len(s) - n
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}

// Scrub replaces every credential trust.CheckSecrets finds, and every literal
// in extra, with [REDACTED].
func Scrub(text string, extra ...string) string {
	text = replaceLiterals(text, extra...)
	merged := secretSpans(text)
	if len(merged) == 0 {
		return text
	}
	var b strings.Builder
	pos := 0
	for _, span := range merged {
		b.WriteString(text[pos:span[0]])
		b.WriteString("[REDACTED]")
		pos = span[1]
	}
	b.WriteString(text[pos:])
	return b.String()
}

func replaceLiterals(text string, extra ...string) string {
	for _, value := range extra {
		if value != "" {
			text = strings.ReplaceAll(text, value, "[REDACTED]")
		}
	}
	return text
}

// secretSpans returns the sorted, merged byte spans of every credential
// trust.CheckSecrets finds in text.
func secretSpans(text string) [][2]int {
	findings := trust.CheckSecrets("", text)
	if len(findings) == 0 {
		return nil
	}
	spans := make([][2]int, 0, len(findings))
	for _, f := range findings {
		spans = append(spans, [2]int{f.Start, f.End})
	}
	return mergeSpans(spans)
}

func redactionSpans(text string, extra ...string) [][2]int {
	spans := secretSpans(text)
	for _, value := range extra {
		if value == "" {
			continue
		}
		for off := 0; off < len(text); {
			i := strings.Index(text[off:], value)
			if i < 0 {
				break
			}
			start := off + i
			spans = append(spans, [2]int{start, start + len(value)})
			off = start + len(value)
		}
	}
	return mergeSpans(spans)
}

func mergeSpans(spans [][2]int) [][2]int {
	if len(spans) == 0 {
		return nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	merged := spans[:1]
	for _, span := range spans[1:] {
		last := &merged[len(merged)-1]
		if span[0] <= last[1] {
			if span[1] > last[1] {
				last[1] = span[1]
			}
			continue
		}
		merged = append(merged, span)
	}
	return merged
}

func scrubText(text string, extra ...string) string {
	return scrubFrom(text, 0, redactionSpans(text, extra...))
}

func scrubFrom(text string, cut int, spans [][2]int) string {
	var b strings.Builder
	pos := cut
	for _, span := range spans {
		if span[1] <= cut {
			continue
		}
		if span[0] > pos {
			b.WriteString(text[pos:span[0]])
		}
		b.WriteString("[REDACTED]")
		pos = span[1]
	}
	b.WriteString(text[pos:])
	return b.String()
}

// SendRequest is one send. Message is literal text, already validated.
type SendRequest struct {
	Lane, LeaseID, NodeID, Pane, PanePID, SessionID, OfferID, Message string
	Identity                                                          *BoundIdentity
}

// SendResult is the send wire result (aceteam PR #13047).
type SendResult struct {
	Status, Reason string
	Replayed       bool
}

// Map is the job output for a send.
func (r SendResult) Map(offerID string) map[string]any {
	out := map[string]any{"status": r.Status, "offer_id": offerID}
	if r.Reason != "" {
		out["reason"] = r.Reason
	}
	if r.Replayed {
		out["replayed"] = true
	}
	return out
}

// Fingerprint binds an offer to its exact destination and message bytes.
func Fingerprint(req SendRequest) string {
	digest := sha256.Sum256([]byte(req.Message))
	identity := BoundIdentity{}
	if req.Identity != nil {
		identity = *req.Identity
	}
	raw, _ := json.Marshal([]string{req.OfferID, req.Lane, req.LeaseID, req.NodeID, req.Pane, req.PanePID, req.SessionID,
		identity.TmuxServerPID, identity.HarnessPID, identity.HarnessStart, hex.EncodeToString(digest[:])})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ValidMessage mirrors the server's literal-message rule: non-empty UTF-8 of
// at most MaxMessageBytes, with no control character other than LF and tab.
func ValidMessage(message string) bool {
	if message == "" || len(message) > MaxMessageBytes || !utf8.ValidString(message) {
		return false
	}
	for _, r := range message {
		if (r < 32 && r != '\n' && r != '\t') || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}

// Send submits req.Message to the pane at most once per offer. An offer that
// already has a record returns it without touching tmux; a pending record
// (an interrupted attempt) reads as submission_unknown. Nothing is typed
// unless the screen is a recognized, empty input box with no dialog, no copy
// mode, no recognized busy indicator and no recent key press from an attached
// client.
func (s *Service) Send(ctx context.Context, req SendRequest) SendResult {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	fp := Fingerprint(req)
	result := SendResult{Status: StatusUnknown}
	if !PanePattern.MatchString(req.Pane) {
		result = s.send(ctx, req, fp)
	} else if unlock, err := s.lockPane(req.Pane); err == nil {
		// Keep the OS lock through preflight, paste, Enter and outcome read.
		// The ledger's shorter Reserve lock alone cannot fence another process.
		result = s.send(ctx, req, fp)
		unlock()
	}
	s.audit(req, result)
	return result
}

func (s *Service) lockPane(id string) (func(), error) {
	if s.Ledger == nil || !filepath.IsAbs(s.Ledger.dir) || !PanePattern.MatchString(id) {
		return nil, ErrLedgerUnavailable
	}
	if err := os.MkdirAll(s.Ledger.dir, 0o700); err != nil {
		return nil, err
	}
	// PanePattern permits digits only after %, so the lock name cannot escape
	// the ledger directory. Never unlink a lock file: all processes need one inode.
	return lockFile(filepath.Join(s.Ledger.dir, "lane-pane-"+id[1:]+".lock"))
}

func replay(entry Entry, fp string) SendResult {
	if entry.Fingerprint != fp {
		return SendResult{Status: StatusRejected, Reason: ReasonOfferMismatch}
	}
	status := entry.Status
	if status != StatusSubmitted && status != StatusRejected {
		status = StatusUnknown
	}
	return SendResult{Status: status, Reason: entry.Reason, Replayed: true}
}

// sendRefusal returns the refusal reason for a send whose bound harness is
// unknown or has no reviewed screen recognizer, or "". The kind comes from
// the node's own process check on the attested identity, never from the
// caller's payload.
func (s *Service) sendRefusal(ctx context.Context, identity *BoundIdentity) string {
	var bound BoundIdentity
	if identity != nil {
		bound = *identity
	}
	kind := ""
	if s.HarnessKind != nil {
		kind = s.HarnessKind(ctx, bound)
	}
	switch {
	case kind == "":
		return ReasonHarnessUnverified
	case !sendableHarnesses[kind]:
		return ReasonHarnessSendUnsupported
	}
	return ""
}

func (s *Service) send(ctx context.Context, req SendRequest, fp string) SendResult {
	unknown := SendResult{Status: StatusUnknown}
	if s.Ledger == nil {
		return unknown
	}
	if prior, ok, err := s.Ledger.Lookup(req.OfferID); err != nil {
		return unknown
	} else if ok {
		return replay(prior, fp)
	}
	// Before any tmux call and without a record, like sendRefusal: the
	// refusal depends only on the message, and lifting it later may send it.
	if strings.Contains(req.Message, "\n") {
		return SendResult{Status: StatusRejected, Reason: ReasonMultilineUnsupported}
	}
	reject := func(reason string) SendResult {
		prior, existed, err := s.Ledger.Reserve(req.OfferID, Entry{Fingerprint: fp, Status: StatusRejected, Reason: reason}, s.now())
		switch {
		case errors.Is(err, ErrLedgerFull):
			return SendResult{Status: StatusRejected, Reason: ReasonLedgerFull}
		case err != nil:
			return unknown
		case existed:
			return replay(prior, fp)
		}
		return SendResult{Status: StatusRejected, Reason: reason}
	}
	p, err := s.resolvePane(ctx, req.Pane)
	if err != nil {
		return reject(refusalReason(err))
	}
	if req.PanePID != "" || req.SessionID != "" {
		if !s.matchesBound(ctx, p, req.PanePID, req.SessionID, req.Identity) {
			return reject("binding_mismatch")
		}
	}
	// After the read-only pane and identity checks, so a dead or restarted
	// harness is still a recorded binding_mismatch, and before preflight, the
	// ledger Reserve and any buffer load: an unsupported harness is refused
	// without leaving a record, so lifting the refusal later can send the offer.
	if reason := s.sendRefusal(ctx, req.Identity); reason != "" {
		return SendResult{Status: StatusRejected, Reason: reason}
	}
	start := s.now()
	if reason := s.preflight(ctx, p, req.Message, start.Add(-HumanActivityWindow), true); reason != "" {
		return reject(reason)
	}
	prior, existed, err := s.Ledger.Reserve(req.OfferID, Entry{Fingerprint: fp, Status: statusPending}, start)
	switch {
	case errors.Is(err, ErrLedgerFull):
		return SendResult{Status: StatusRejected, Reason: ReasonLedgerFull}
	case err != nil:
		return unknown
	case existed:
		return replay(prior, fp)
	}
	outcome := s.submit(ctx, p, req.Message, start, req.PanePID, req.SessionID, req.Identity)
	if err := s.Ledger.Settle(req.OfferID, fp, outcome.Status, outcome.Reason, s.now()); err != nil {
		// The pending record stays, and it already reads as unknown.
		if outcome.Status == StatusSubmitted {
			return outcome
		}
		return unknown
	}
	return outcome
}

// preflight returns the refusal reason for the pane's current state, or "".
// wantEmpty selects the pre-paste check (an empty box) over the post-paste
// check (the box holds exactly message).
func (s *Service) preflight(ctx context.Context, p pane, message string, since time.Time, wantEmpty bool) string {
	if p.dead || p.inputOff || p.synced {
		return ReasonUnknownScreen
	}
	if p.inMode {
		return ReasonHumanDriving
	}
	latest, err := s.latestActivity(ctx, p)
	if err != nil {
		return ReasonUnknownScreen
	}
	if !latest.IsZero() && !latest.Before(since.Truncate(time.Second)) {
		return ReasonHumanDriving
	}
	text, err := s.captureText(ctx, p)
	if err != nil {
		return ReasonUnknownScreen
	}
	screen := ReadScreen(text)
	switch {
	case screen.Kind == ScreenDialog:
		return ReasonHumanPromptOpen
	case screen.Kind != ScreenPrompt:
		return ReasonUnknownScreen
	case wantEmpty && screen.Draft != "":
		return ReasonHumanDraftPending
	case !wantEmpty && !draftHolds(screen.Draft, message):
		return ReasonUnknownScreen
	case screen.Busy:
		return ReasonHarnessBusy
	}
	return ""
}

func (s *Service) submit(ctx context.Context, p pane, message string, start time.Time, panePID, sessionID string, identity *BoundIdentity) SendResult {
	unknown := SendResult{Status: StatusUnknown}
	buffer, err := bufferName()
	if err != nil {
		return SendResult{Status: StatusRejected, Reason: ReasonTmuxUnavailable}
	}
	if _, err := s.Exec(ctx, []byte(message), "load-buffer", "-b", buffer, "-"); err != nil {
		// Nothing reached the pane; only the server's buffer may hold it.
		_, _ = s.Exec(context.WithoutCancel(ctx), nil, "delete-buffer", "-b", buffer)
		return SendResult{Status: StatusRejected, Reason: ReasonTmuxUnavailable}
	}
	if panePID != "" || sessionID != "" {
		current, err := s.resolvePane(ctx, p.id)
		if err != nil || current.session != p.session || !s.matchesBound(ctx, current, panePID, sessionID, identity) {
			_, _ = s.Exec(context.WithoutCancel(ctx), nil, "delete-buffer", "-b", buffer)
			return SendResult{Status: StatusRejected, Reason: "binding_mismatch"}
		}
	}
	// The process kind is read again right before the paste: an exec keeps the
	// pid and start time, so the identity recheck alone would not notice it.
	if reason := s.sendRefusal(ctx, identity); reason != "" {
		_, _ = s.Exec(context.WithoutCancel(ctx), nil, "delete-buffer", "-b", buffer)
		return SendResult{Status: StatusRejected, Reason: reason}
	}
	// -p wraps the text in bracketed-paste markers when the harness asked for
	// them, and -r keeps LF as LF. Send refuses a message holding LF, because
	// without the markers a raw LF can submit early. -d deletes the buffer.
	if _, err := s.Exec(ctx, nil, "paste-buffer", "-d", "-p", "-r", "-b", buffer, "-t", p.id); err != nil {
		_, _ = s.Exec(context.WithoutCancel(ctx), nil, "delete-buffer", "-b", buffer)
		return unknown
	}
	if s.settle(ctx) != nil {
		return unknown
	}
	again, err := s.resolvePane(ctx, p.id)
	if err != nil || again.session != p.session {
		return unknown
	}
	if panePID != "" || sessionID != "" {
		if !s.matchesBound(ctx, again, panePID, sessionID, identity) {
			return unknown
		}
	}
	// Any key press since this send began means a human is in the box with
	// the pasted text: never press Enter on their behalf.
	if reason := s.preflight(ctx, again, message, start, false); reason != "" {
		return unknown
	}
	if panePID != "" || sessionID != "" {
		current, err := s.resolvePane(ctx, p.id)
		if err != nil || current.session != p.session || !s.matchesBound(ctx, current, panePID, sessionID, identity) {
			return unknown
		}
	}
	if _, err := s.Exec(ctx, nil, "send-keys", "-t", p.id, "Enter"); err != nil {
		return unknown
	}
	if s.settle(ctx) != nil {
		return unknown
	}
	// A key press from any attached client since the send began may have
	// landed before, with or after the Enter: the outcome is then unknown.
	if latest, err := s.latestActivity(ctx, again); err != nil || (!latest.IsZero() && !latest.Before(start.Truncate(time.Second))) {
		return unknown
	}
	text, err := s.captureText(ctx, again)
	if err != nil {
		return unknown
	}
	if screen := ReadScreen(text); screen.Kind == ScreenPrompt && screen.Draft == "" {
		return SendResult{Status: StatusSubmitted}
	}
	return unknown
}

func bufferName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "citadel-lane-" + hex.EncodeToString(b[:]), nil
}

func refusalReason(err error) string {
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return refusal.Reason
	}
	return ReasonTmuxUnavailable
}

func (s *Service) audit(req SendRequest, result SendResult) {
	if s.Audit == nil {
		return
	}
	reason := result.Reason
	if reason == "" {
		reason = "-"
	}
	s.Audit("[lane] audit send lane=%s pane=%s offer=%s outcome=%s reason=%s replayed=%t",
		req.Lane, req.Pane, req.OfferID, result.Status, reason, result.Replayed)
}
