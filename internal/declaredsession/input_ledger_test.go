package declaredsession

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestInputLedgerSurvivesRendererLossAndAccountsForLaterInput(t *testing.T) {
	for _, failure := range []string{"resize", "output", "unsupported harness", "factory", "EOF"} {
		t.Run(failure, func(t *testing.T) {
			h, _ := holderFixture()
			h.child = newFakeChild()
			h.terminal = &terminalIO{queue: make(chan inputOperation, 4), generation: h.state.ChildGeneration}
			h.declaration.Harness = "codex"
			if failure == "unsupported harness" {
				h.declaration.Harness = "other"
			}
			if failure == "factory" {
				h.newScreen = func(string, int, int, *inputLedger) (*holderScreen, error) {
					return nil, errScreenModel
				}
			}
			h.startScreen()
			t.Cleanup(func() { h.retireObservation("fixture_retired") })
			ledger := h.inputLedger
			if ledger == nil {
				t.Fatal("renderer availability prevented ledger initialization")
			}
			key := ledger.key
			viewer := testViewer(strings.Repeat("a", 32), false)
			h.viewers[viewer.id], h.controller = viewer, viewer.id
			admit := func(text string) {
				t.Helper()
				f := frame("input")
				f.Data = []byte(text)
				if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); reply.err != nil {
					t.Fatal("synthetic input refused")
				}
			}
			admit("first-fixture")
			at := ledger.draftSince
			switch failure {
			case "resize":
				f := frame("resize")
				f.Cols, f.Rows = 100, 40
				if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); reply.err != nil {
					t.Fatal("synthetic resize refused")
				}
			case "output":
				h.output(outputPart{generation: h.state.ChildGeneration, data: []byte("\x1b[999z")})
			case "EOF":
				h.output(outputPart{generation: h.state.ChildGeneration, err: io.EOF})
			}
			admit("later-fixture")
			h.startScreen() // Same-generation retry must not erase history.
			if h.screen != nil || h.inputLedger != ledger || ledger.closed || ledger.failed || ledger.key != key || len(ledger.history) != 2 || ledger.sequence != 2 || ledger.inputBytes != uint64(len("first-fixturelater-fixture")) || !ledger.draftSince.Equal(at) {
				t.Fatal("renderer loss erased or replaced generation input accounting")
			}
			if got := h.observeScreen(); got.InputState != "unknown" || got.Text != "" {
				t.Fatal("missing renderer produced a current layout")
			}
			if h.storageFailed || h.quarantined || h.state.Phase != "running" {
				t.Fatal("renderer loss affected process control")
			}
			history := ledger.history
			h.retireObservation("fixture_retired")
			if !ledger.closed || ledger.key != [32]byte{} || len(ledger.history) != 0 || history[0] != (inputMetadata{}) || history[1] != (inputMetadata{}) || h.inputLedger != nil {
				t.Fatal("generation retirement retained ledger key or metadata")
			}
		})
	}
}

func TestInputLedgerUsesStoredPeerAndCurrentControllerEpoch(t *testing.T) {
	h := holderScreenFixture(t)
	h.epoch = 7
	viewer := testViewer(strings.Repeat("a", 32), false)
	viewer.peerPID = 3017 // synthetic kernel-credential fixture, not a real peer
	h.viewers[viewer.id], h.controller = viewer, viewer.id
	forged := testViewer(viewer.id, false)
	forged.peerPID = 9999
	f := frame("input")
	f.Data = []byte("fixture")
	if reply := h.viewerOperation(holderRequest{viewer: forged, frame: f}); reply.err != nil {
		t.Fatal("synthetic controller input refused")
	}
	first := h.inputLedger.history[0]
	if first.Origin != (inputOrigin{Source: "local_peer", PeerPID: 3017, Epoch: 7, Generation: h.state.ChildGeneration}) || first.Controller != viewer.id {
		t.Fatal("request-supplied peer replaced stored connection metadata")
	}
	// Model a completed existing role barrier. Attribution changes with the
	// actor's controller epoch, not data supplied on the input frame.
	next := testViewer(strings.Repeat("b", 32), false)
	next.peerPID = 4018
	h.viewers[next.id], h.controller = next, next.id
	h.epoch++
	if reply := h.viewerOperation(holderRequest{viewer: next, frame: f}); reply.err != nil {
		t.Fatal("synthetic next controller input refused")
	}
	second := h.inputLedger.history[1]
	if second.Origin != (inputOrigin{Source: "local_peer", PeerPID: 4018, Epoch: 8, Generation: h.state.ChildGeneration}) || second.Controller != next.id || second.Sequence != first.Sequence+1 {
		t.Fatal("next controller reused earlier provenance")
	}
}

func TestInputLedgerNeverAcceptsHumanOrRemoteClaimsFromOriginLabels(t *testing.T) {
	for _, origin := range []inputOrigin{
		{Source: "human", PeerPID: 3017, Epoch: 1, Generation: 1},
		{Source: "remote", PeerPID: 3017, Epoch: 1, Generation: 1},
		{Source: "unknown", PeerPID: 3017},
		{Source: "local_peer", Epoch: 1, Generation: 1},
		{Source: "local_peer", PeerPID: 3017, Generation: 1},
		{Source: "local_peer", PeerPID: 3017, Epoch: 1},
	} {
		ledger, err := newInputLedger([32]byte{1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.inputFrom(time.Now(), strings.Repeat("a", 32), origin, []byte("fixture")); err == nil || len(ledger.history) != 0 || !ledger.failed {
			t.Fatal("unsupported or incomplete provenance produced accounting")
		}
		ledger.close()
	}
}

func TestInputOriginMetadataIsNotAcceptedOnTheClientWire(t *testing.T) {
	for _, raw := range []string{
		`{"version":2,"op":"input","data":"eA==","peer_pid":3017}`,
		`{"version":2,"op":"input","data":"eA==","source":"local_peer"}`,
		`{"version":2,"op":"input","data":"eA==","epoch":7}`,
		`{"version":2,"op":"input","data":"eA==","generation":1}`,
		`{"version":2,"op":"input","data":"eA==","input_outcome":{"sequence":1,"outcome":"applied"}}`,
		`{"version":2,"op":"input","data":"eA==","origin":{"source":"local_peer","peer_pid":3017,"epoch":7,"generation":1}}`,
	} {
		if _, err := decodeFrame([]byte(raw)); err == nil {
			t.Fatal("client frame accepted holder-only provenance")
		}
	}
}

func TestAttachmentKeepsConnectionPeerMetadataOutsideTheWireFrame(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, _ := holderFixture()
	server := &holderServers{holder: h, ctx: ctx}
	conn := newRefusalConnection() // in-memory script, no OS socket
	defer conn.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.serveAttachment(ctx, cancel, &framedConn{conn: conn}, frame("attach"), 3017)
	}()
	select {
	case request := <-h.requests:
		if request.viewer == nil || request.viewer.peerPID != 3017 || len(request.viewer.id) != 32 {
			t.Fatal("connection worker lost peer metadata")
		}
		raw, err := json.Marshal(request.frame)
		if err != nil || strings.Contains(string(raw), "peer_pid") {
			t.Fatal("peer credential became a caller-controlled frame field")
		}
		request.reply <- holderReply{err: ErrRole}
	case <-time.After(time.Second):
		t.Fatal("fake attachment did not reach actor")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("fake refused attachment did not retire")
	}
}

func TestInputLedgerFailureDoesNotAllocateAUsableRendererOrRetrySameGeneration(t *testing.T) {
	h, _ := holderFixture()
	h.declaration.Harness = "codex"
	calls := 0
	var partial *inputLedger
	h.newInput = func() (*inputLedger, error) {
		calls++
		ledger, _ := newInputLedger([32]byte{1})
		partial = ledger
		return ledger, errInputLedger
	}
	h.newScreen = func(string, int, int, *inputLedger) (*holderScreen, error) {
		t.Fatal("renderer constructed without usable accounting")
		return nil, errScreenModel
	}
	h.startScreen()
	h.startScreen()
	if calls != 1 || h.inputLedger != nil || h.screen != nil || h.screenReason != "input_unavailable" || h.storageFailed || partial == nil || !partial.closed || partial.key != [32]byte{} {
		t.Fatal("failed ledger became usable or was silently retried")
	}
}

func TestInputLedgerRefusesZeroKeyWithoutProducingMetadata(t *testing.T) {
	ledger := &inputLedger{}
	if _, err := ledger.input(time.Now(), strings.Repeat("a", 32), []byte("fixture")); err == nil || len(ledger.history) != 0 || !ledger.failed {
		t.Fatal("zero-key ledger produced input fingerprints")
	}
	h, _ := holderFixture()
	h.newInput = func() (*inputLedger, error) { return &inputLedger{}, nil }
	h.startScreen()
	if h.inputLedger != nil || h.screen != nil || h.screenReason != "input_unavailable" {
		t.Fatal("zero-key factory was admitted")
	}
}

func TestRejectedRendererCannotRetireTheHoldersBorrowedLedger(t *testing.T) {
	h, _ := holderFixture()
	h.declaration.Harness = "codex"
	h.newScreen = func(harness string, cols, rows int, ledger *inputLedger) (*holderScreen, error) {
		model, err := newHolderScreenWithLedger(harness, cols, rows, ledger)
		if err != nil {
			t.Fatal(err)
		}
		return model, errScreenModel
	}
	h.startScreen()
	defer h.retireObservation("fixture_retired")
	if h.screen != nil || h.inputLedger == nil || h.inputLedger.closed || h.inputLedger.key == [32]byte{} {
		t.Fatal("renderer factory retired holder-owned generation accounting")
	}
}

func TestInputLedgerPrivacyBoundsAndRetirementWithoutRenderer(t *testing.T) {
	ledger, err := newInputLedger([32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.close()
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for range inputHistorySize + 3 {
		if _, err := ledger.input(at, strings.Repeat("a", 32), []byte("private-fixture\r\n")); err != nil {
			t.Fatal(err)
		}
	}
	if len(ledger.history) != inputHistorySize || ledger.history[0].Sequence != 4 || ledger.observation().InputState != "unknown" {
		t.Fatal("standalone ledger is unbounded or claims layout")
	}
	raw, err := json.Marshal(ledger.history)
	if err != nil || strings.Contains(string(raw), "private-fixture") || strings.Contains(fmt.Sprintf("%v %+v %#v", ledger, ledger, ledger), "private-fixture") {
		t.Fatal("standalone ledger retains private input text")
	}
	history := ledger.history
	ledger.close()
	if ledger.key != [32]byte{} || len(ledger.history) != 0 || !ledger.lastInput.IsZero() || !ledger.draftSince.IsZero() || history[0] != (inputMetadata{}) {
		t.Fatal("ledger retirement retained metadata")
	}
	if _, err := ledger.input(at, strings.Repeat("a", 32), []byte("later")); err == nil {
		t.Fatal("retired ledger accepted input")
	}
}
