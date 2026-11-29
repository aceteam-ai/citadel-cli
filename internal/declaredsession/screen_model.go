package declaredsession

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/charmbracelet/x/vt"
)

const (
	maxScreenCols    = 160
	maxScreenRows    = 64
	maxScreenText    = 8 << 10
	inputHistorySize = 64
)

var errScreenModel = errors.New("declared session screen unavailable")

// inputMetadata contains no input text. Controller identifies a local holder
// connection, not an attested human or remote principal. The keyed digest uses
// a per-model ephemeral key, not a reusable fingerprint of short private input.
type inputMetadata struct {
	Sequence   uint64    `json:"sequence"`
	At         time.Time `json:"at"`
	Controller string    `json:"controller"`
	Length     int       `json:"length"`
	Digest     string    `json:"digest"`
}

// screenObservation is intentionally separate from persisted State/Event and
// the wire protocol. This checkpoint does not export screen text through status.
// Empty describes only a recognized input layout, never native idle authority.
type screenObservation struct {
	InputState            string
	Text                  string `json:"-"`
	DraftSince            time.Time
	LastControllerInput   time.Time
	UnconfirmedInputBytes uint64
}

// holderScreen is actor-owned. Only its response drain runs concurrently, and
// all generated terminal replies are discarded, never sent to the PTY. Call
// close when the model is retired. No external logger, callbacks, clipboard or
// action is installed. The bounded current screen is separate from console logs.
type holderScreen struct {
	term         *vt.Emulator
	replyPipe    io.Closer
	parser       *ansi.Parser
	partialBytes int
	drainDone    chan struct{}
	harness      string
	key          [32]byte
	history      []inputMetadata
	sequence     uint64
	inputBytes   uint64
	lastInput    time.Time
	draftSince   time.Time
	failed       bool
	closed       bool
}

func newHolderScreen(harness string, cols, rows int, key [32]byte) (*holderScreen, error) {
	if cols < 1 || cols > maxScreenCols || rows < 1 || rows > maxScreenRows || key == [32]byte{} {
		return nil, errScreenModel
	}
	t := vt.NewEmulator(cols, rows)
	// The pinned revision retains only the current main and alternate buffers,
	// not an unbounded scrollback history.
	pipe, ok := t.InputPipe().(io.Closer)
	if !ok {
		_ = t.Close()
		return nil, errScreenModel
	}
	m := &holderScreen{term: t, replyPipe: pipe, harness: harness, key: key, drainDone: make(chan struct{})}
	m.parser = ansi.NewParser()
	m.parser.SetDataSize(1) // parser state only, no duplicate OSC/string history
	t.SetLogger(m)          // taint-only diagnostic sink; no formatting or logging
	go func() {
		defer close(m.drainDone)
		_, _ = io.Copy(io.Discard, t)
	}()
	return m, nil
}

// Printf is the pinned emulator's diagnostic callback. It also reports known
// mode changes, not just unsupported sequences. Accept only that exact format
// and the finite set of modes whose effects the renderer implements. All other
// diagnostics taint the observation. Never format or retain the arguments:
// unsupported-sequence diagnostics can contain private screen bytes.
func (m *holderScreen) Printf(format string, args ...any) {
	if format == "setting mode %T(%v) to %v" && len(args) == 3 {
		mode, ok := args[0].(ansi.Mode)
		duplicate, duplicateOK := args[1].(ansi.Mode)
		setting, settingOK := args[2].(ansi.ModeSetting)
		if ok && duplicateOK && mode == duplicate && settingOK && (setting == ansi.ModeSet || setting == ansi.ModeReset) {
			switch mode {
			case ansi.CursorKeysMode, ansi.OriginMode, ansi.AutoWrapMode,
				ansi.X10MouseMode, ansi.LineFeedNewLineMode, ansi.TextCursorEnableMode,
				ansi.NumericKeypadMode, ansi.LeftRightMarginMode, ansi.NormalMouseMode,
				ansi.HighlightMouseMode, ansi.ButtonEventMouseMode, ansi.AnyEventMouseMode,
				ansi.FocusEventMode, ansi.SgrExtMouseMode, ansi.AltScreenMode,
				ansi.SaveCursorMode, ansi.AltScreenSaveCursorMode, ansi.BracketedPasteMode:
				return
			}
		}
	}
	m.failed = true
}

func (*holderScreen) String() string       { return "declared session screen model" }
func (*holderScreen) GoString() string     { return "declared session screen model" }
func (screenObservation) String() string   { return "declared session screen observation" }
func (screenObservation) GoString() string { return "declared session screen observation" }

func (m *holderScreen) close() error {
	if m == nil || m.closed {
		return nil
	}
	m.closed = true
	// Close the pipe before changing Emulator.closed, then join its reader.
	// Emulator.Read itself reads that field without synchronization.
	pipeErr := m.replyPipe.Close()
	<-m.drainDone
	termErr := m.term.Close()
	m.term = nil
	m.parser = nil
	clear(m.key[:])
	clear(m.history)
	m.history = nil
	m.harness = ""
	m.partialBytes, m.sequence, m.inputBytes = 0, 0, 0
	m.lastInput, m.draftSince = time.Time{}, time.Time{}
	if pipeErr != nil || termErr != nil {
		return errScreenModel
	}
	return nil
}

func (m *holderScreen) output(data []byte) error {
	if m == nil || m.closed || m.failed {
		return errScreenModel
	}
	if len(data) > outputChunkSize {
		m.failed = true
		return errScreenModel
	}
	for _, b := range data {
		m.parser.Advance(b)
		if m.parser.State() == parser.GroundState {
			m.partialBytes = 0
		} else {
			m.partialBytes++
		}
		if m.partialBytes > maxScreenText {
			m.failed = true
			return errScreenModel
		}
	}
	if n, err := m.term.Write(data); err != nil || n != len(data) {
		m.failed = true
		return errScreenModel
	}
	if m.failed {
		return errScreenModel
	}
	return nil
}

func (m *holderScreen) resize(cols, rows int) error {
	if m == nil || m.closed || m.failed {
		return errScreenModel
	}
	if cols < 1 || cols > maxScreenCols || rows < 1 || rows > maxScreenRows {
		m.failed = true // never show an old screen as the new dimensions
		return errScreenModel
	}
	m.term.Resize(cols, rows)
	return nil
}

func (m *holderScreen) input(at time.Time, controller string, data []byte) (inputMetadata, error) {
	if m == nil || m.closed || m.failed || at.IsZero() || at.Before(m.lastInput) || len(data) == 0 || len(data) > maxInputBytes || len(controller) != 32 || m.sequence == ^uint64(0) || ^uint64(0)-m.inputBytes < uint64(len(data)) {
		if m != nil {
			m.failed = true
		}
		return inputMetadata{}, errScreenModel
	}
	for _, ch := range controller {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			m.failed = true
			return inputMetadata{}, errScreenModel
		}
	}
	m.sequence++
	m.inputBytes += uint64(len(data))
	m.lastInput = at.UTC()
	if m.draftSince.IsZero() {
		m.draftSince = m.lastInput
	}
	mac := hmac.New(sha256.New, m.key[:])
	_, _ = mac.Write(data)
	event := inputMetadata{Sequence: m.sequence, At: m.lastInput, Controller: controller, Length: len(data), Digest: "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))}
	if len(m.history) == inputHistorySize {
		copy(m.history, m.history[1:])
		m.history[len(m.history)-1] = event
	} else {
		m.history = append(m.history, event)
	}
	return event, nil
}

func (m *holderScreen) observe() screenObservation {
	result := screenObservation{InputState: "unknown"}
	if m == nil || m.closed || m.failed || m.parser.State() != parser.GroundState {
		return result
	}
	select {
	case <-m.drainDone:
		return result
	default:
	}
	result.LastControllerInput, result.UnconfirmedInputBytes = m.lastInput, m.inputBytes
	result.DraftSince = m.draftSince
	text := m.term.String()
	if len(text) > maxScreenText {
		return result
	}
	result.Text = text
	if !oneOf(m.harness, "claude-code", "codex", "qwen", "ace-cli") {
		return result
	}
	screen := laneop.ReadScreen(text)
	if screen.Kind != laneop.ScreenPrompt || screen.Busy {
		return result
	}
	if strings.TrimSpace(screen.Draft) != "" {
		result.InputState = "draft"
	} else if m.inputBytes == 0 {
		result.InputState = "empty"
	}
	// Enter, LF, bracketed paste, a timeout or a stale empty redraw cannot
	// clear unconfirmed input. A separately reviewed write/submit observation
	// must reconcile it before holder status can claim empty after input.
	return result
}
