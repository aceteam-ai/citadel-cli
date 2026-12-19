package declaredsession

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const modelRule = "────────────────────────────────────────"

func modelFrame(draft string) string {
	return "\x1b[2J\x1b[H" + modelRule + "\r\n> " + draft + "\r\n" + modelRule + "\r\n"
}

func screenFixture(t *testing.T, harness string) *holderScreen {
	t.Helper()
	key := [32]byte{1, 2, 3}
	m, err := testScreenWithKey(t, harness, 80, 12, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func testScreenWithKey(t *testing.T, harness string, cols, rows int, key [32]byte) (*holderScreen, error) {
	t.Helper()
	ledger, err := newInputLedger(key)
	if err != nil {
		return nil, err
	}
	t.Cleanup(ledger.close)
	return newHolderScreenWithLedger(harness, cols, rows, ledger)
}

func TestScreenModelEmulatesRepaintAndSplitUTF8(t *testing.T) {
	m := screenFixture(t, "codex")
	if got := m.observe(); got.InputState != "unknown" {
		t.Fatal("new model inferred empty")
	}
	for _, state := range []struct{ text, want string }{{"", "empty"}, {"private-draft", "draft"}, {"", "empty"}} {
		// Every byte is a separate output chunk, including UTF-8 glyphs and
		// CSI sequences. A partial parser frame must not retain an old empty.
		for _, b := range []byte(modelFrame(state.text)) {
			if err := m.output([]byte{b}); err != nil {
				t.Fatal(err)
			}
		}
		got := m.observe()
		if got.InputState != state.want || !strings.Contains(got.Text, modelRule) {
			t.Fatalf("state=%s want=%s", got.InputState, state.want)
		}
	}
	if err := m.output([]byte("\x1b[")); err != nil {
		t.Fatal(err)
	}
	if got := m.observe(); got.InputState != "unknown" || got.Text != "" {
		t.Fatal("partial escape reused a screen")
	}
}

func TestScreenModelRefusesUnsupportedOrBusyLayouts(t *testing.T) {
	for _, tc := range []struct{ name, harness, frame string }{
		{"unknown harness", "other", modelFrame("")},
		{"shell prompt", "codex", "ordinary output\r\n$ "},
		{"dialog", "claude-code", "Do you want to proceed?\r\n ❯ 1. Yes\r\n"},
		{"busy", "codex", strings.Replace(modelFrame(""), "\x1b[H", "\x1b[HWorking (esc to interrupt)\r\n", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := screenFixture(t, tc.harness)
			if err := m.output([]byte(tc.frame)); err != nil {
				t.Fatal(err)
			}
			if got := m.observe(); got.InputState != "unknown" {
				t.Fatalf("layout inferred %s", got.InputState)
			}
		})
	}
}

func TestScreenModelInputMetadataIsKeyedBoundedAndNeverClearedByEnter(t *testing.T) {
	m := screenFixture(t, "codex")
	if err := m.output([]byte(modelFrame(""))); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	const input = "private-input-content"
	controller := strings.Repeat("a", 32)
	event, err := m.input(at, controller, []byte(input))
	if err != nil || event.Sequence != 1 || event.Length != len(input) || event.Controller != controller || !event.At.Equal(at) {
		t.Fatal(event, err)
	}
	plain := sha256.Sum256([]byte(input))
	if event.Digest == "hmac-sha256:"+hex.EncodeToString(plain[:]) || len(event.Digest) != len("hmac-sha256:")+64 {
		t.Fatal("not a keyed digest")
	}
	raw, _ := json.Marshal(event)
	if strings.Contains(string(raw), input) {
		t.Fatal("input recorded in metadata")
	}
	for range inputHistorySize + 3 {
		if _, err := m.input(at, controller, []byte("\x1b[200~line\r\n\x1b[201~\r")); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.history) != inputHistorySize || m.history[0].Sequence != 5 {
		t.Fatal("history is not bounded", len(m.history))
	}
	// A fresh-looking empty redraw still cannot clear unconfirmed writes.
	if err := m.output([]byte(modelFrame(""))); err != nil {
		t.Fatal(err)
	}
	got := m.observe()
	if got.InputState != "unknown" || got.UnconfirmedInputBytes == 0 || !got.DraftSince.Equal(at) || !got.LastControllerInput.Equal(at) {
		t.Fatal("input debt cleared")
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", got, got, m), input) {
		t.Fatal("diagnostics reflect screen or key")
	}
	raw, _ = json.Marshal(got)
	if strings.Contains(string(raw), modelRule) || strings.Contains(string(raw), "Text") {
		t.Fatal("screen text leaked through status JSON")
	}
	other, err := testScreenWithKey(t, "codex", 80, 12, [32]byte{9})
	if err != nil {
		t.Fatal(err)
	}
	defer other.close()
	different, err := other.input(at, controller, []byte(input))
	if err != nil || different.Digest == event.Digest {
		t.Fatal("digest reused across keys", err)
	}
}

func TestScreenModelUnknownSequencesAndBoundsTaintInsteadOfReusingEmpty(t *testing.T) {
	for _, variant := range []string{"oversize output", "oversize sequence", "unsupported CSI", "unsupported mode", "resize", "backward clock", "counter overflow"} {
		t.Run(variant, func(t *testing.T) {
			m := screenFixture(t, "codex")
			if err := m.output([]byte(modelFrame(""))); err != nil {
				t.Fatal(err)
			}
			var err error
			switch variant {
			case "oversize output":
				err = m.output(make([]byte, outputChunkSize+1))
			case "oversize sequence":
				err = m.output([]byte("\x1b]0;" + strings.Repeat("x", maxScreenText+1)))
			case "unsupported CSI":
				err = m.output([]byte("\x1b[999z"))
			case "unsupported mode":
				err = m.output([]byte("\x1b[?99999h"))
			case "resize":
				err = m.resize(maxScreenCols+1, 24)
			case "backward clock":
				m.lastInput = time.Now()
				_, err = m.input(m.lastInput.Add(-time.Second), strings.Repeat("a", 32), []byte("x"))
			case "counter overflow":
				m.sequence = ^uint64(0)
				_, err = m.input(time.Now(), strings.Repeat("a", 32), []byte("x"))
			}
			if err == nil || m.observe().InputState != "unknown" {
				t.Fatal("invalid evidence retained empty", err)
			}
		})
	}
}

func TestScreenModelKnownModesDoNotInvalidateLayout(t *testing.T) {
	m := screenFixture(t, "codex")
	if err := m.output([]byte("\x1b[?25l\x1b[?2004h" + modelFrame("fixture-draft") + "\x1b[?25h\x1b[?2004l")); err != nil {
		t.Fatal(err)
	}
	if got := m.observe(); got.InputState != "draft" || !strings.Contains(got.Text, "fixture-draft") {
		t.Fatal("supported mode invalidated layout")
	}
	// A diagnostic from a future dependency revision cannot silently become
	// trusted, even when it resembles the allowlisted notification.
	m.Printf("setting mode changed: %v", "private-fixture")
	if !m.failed || m.observe().InputState != "unknown" {
		t.Fatal("unrecognized diagnostic retained layout")
	}
}

func TestScreenModelBoundsRenderedBytesAndOmitsNonvisualMetadata(t *testing.T) {
	t.Run("rendered bytes", func(t *testing.T) {
		m := screenFixture(t, "codex")
		// Cell count alone does not bound UTF-8 bytes in a combining cluster.
		data := "A" + strings.Repeat("\u0301", maxScreenText/2+1)
		if err := m.output([]byte(data)); err == nil || m.observe().InputState != "unknown" {
			t.Fatal("oversize rendered bytes retained a usable model")
		}
	})
	t.Run("nonvisual metadata", func(t *testing.T) {
		m := screenFixture(t, "codex")
		for i, data := range []string{"\x1b]0;fixture-title\a", "\x1b]7;fixture-directory\a", "\x1b]8;fixture-link;fixture-params\x1b\\", modelFrame(""), "\x1b]8;;\x1b\\"} {
			if err := m.output([]byte(data)); err != nil {
				t.Fatalf("nonvisual OSC part %d invalidated model: %v", i, err)
			}
		}
		if m.observe().InputState != "empty" {
			t.Fatal("nonvisual OSC changed recognized layout")
		}
		for y := 0; y < m.term.Height(); y++ {
			for x := 0; x < m.term.Width(); x++ {
				if cell := m.term.CellAt(x, y); cell != nil && (cell.Link.URL != "" || cell.Link.Params != "") {
					t.Fatal("plain screen renderer retained hyperlink metadata")
				}
			}
		}
	})
}

func TestScreenModelDiscardsRepliesAndClosesDrain(t *testing.T) {
	m := screenFixture(t, "codex")
	if _, err := m.input(time.Now(), strings.Repeat("a", 32), []byte("private-fixture")); err != nil {
		t.Fatal(err)
	}
	// Retirement also clears the backing array, not only the slice header.
	history := m.history
	ledger := m.inputLedger
	done := make(chan error, 1)
	go func() { done <- m.output([]byte("\x1b[6n")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("terminal response blocked model")
	}
	if err := m.close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.drainDone:
	default:
		t.Fatal("drain still running")
	}
	if m.inputLedger != nil || m.term != nil || m.parser != nil || m.observe().InputState != "unknown" {
		t.Fatal("closed model retained active state")
	}
	if ledger.closed || ledger.key == [32]byte{} || len(ledger.history) != 1 {
		t.Fatal("renderer retired its borrowed input ledger")
	}
	ledger.close() // generation owner retires accounting separately
	if ledger.key != [32]byte{} || len(ledger.history) != 0 || history[0] != (inputMetadata{}) || m.harness != "" || !ledger.lastInput.IsZero() || !ledger.draftSince.IsZero() || ledger.inputBytes != 0 || ledger.sequence != 0 {
		t.Fatal("retired generation retained input metadata")
	}
	if err := m.close(); err != nil {
		t.Fatal("close not idempotent")
	}
}

func TestScreenModelAlternateBufferCannotReconcileInput(t *testing.T) {
	m := screenFixture(t, "codex")
	if err := m.output([]byte(modelFrame(""))); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := m.input(at, strings.Repeat("a", 32), []byte("unsubmitted-fixture")); err != nil {
		t.Fatal(err)
	}
	for _, frame := range []string{"\x1b[?1049h" + modelFrame(""), "\x1b[?1049l"} {
		if err := m.output([]byte(frame)); err != nil {
			t.Fatal(err)
		}
		got := m.observe()
		if got.InputState != "unknown" || got.UnconfirmedInputBytes != uint64(len("unsubmitted-fixture")) || !got.DraftSince.Equal(at) {
			t.Fatal("buffer switch reconciled unconfirmed input")
		}
	}
}

func TestScreenModelLostReplyDrainDoesNotLeaveIdleObservation(t *testing.T) {
	m := screenFixture(t, "codex")
	if err := m.output([]byte(modelFrame(""))); err != nil {
		t.Fatal(err)
	}
	if err := m.replyPipe.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.drainDone:
	case <-time.After(time.Second):
		t.Fatal("drain did not end")
	}
	if m.observe().InputState != "unknown" {
		t.Fatal("lost drain retained empty")
	}
}

func FuzzHolderScreenBoundedOutput(f *testing.F) {
	for _, raw := range []string{modelFrame(""), "\x1b[99999999;99999999H", "\x1b]52;c;fixture\a", "\x1b[?1049htext\x1b[?1049l", "\xf0\x9f", "\x1bPunsupported\x1b\\"} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > outputChunkSize {
			t.Skip()
		}
		m := screenFixture(t, "codex")
		_ = m.output(raw)
		got := m.observe()
		if len(got.Text) > maxScreenText || !oneOf(got.InputState, "empty", "draft", "unknown") {
			t.Fatal("unbounded or invalid observation")
		}
	})
}
