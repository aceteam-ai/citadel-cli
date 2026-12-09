package harnessdriver

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// These are synthetic supplied-subset fixtures, not vendor-generated contracts.
// The subprocess is this test executable, never an installed vendor binary.
//
//go:embed testdata/codex-models.ndjson
var processModelFixture []byte

//go:embed testdata/codex-turn.ndjson
var processTurnFixture []byte

//go:embed testdata/codex-turn-events.ndjson
var processEventFixture []byte

func TestHarnessSyntheticProcess(t *testing.T) {
	if scenario := os.Getenv("HARNESS_SYNTHETIC_CHILD"); scenario != "" {
		os.Exit(runHarnessSyntheticProcess(scenario))
	}
}

func runHarnessSyntheticProcess(scenario string) int {
	if scenario != "complete" && scenario != "large" && scenario != "early-eof" && scenario != "truncated" && scenario != "cancel" {
		return 60
	}
	working, err := os.Getwd()
	if err != nil || working != os.Getenv("HOME") || os.Getenv("HARNESS_PARENT_SENTINEL") != "" {
		return 61
	}
	input, err := NewLineReader(os.Stdin, 1024)
	if err != nil {
		return 62
	}
	line, err := input.Next()
	if err != nil || !bytes.Equal(line, []byte(`{"fixture":"catalog"}`)) {
		return 63
	}
	// More than pipe capacity, before stdout: a serial stderr drain stalls here.
	if _, err := io.Copy(os.Stderr, strings.NewReader(strings.Repeat("stderr-only-marker", 128<<10))); err != nil {
		return 64
	}
	// Both catalog pages in one Write; the client must preserve buffered lines.
	if _, err := os.Stdout.Write(processModelFixture); err != nil {
		return 65
	}
	line, err = input.Next()
	if err != nil || !bytes.Equal(line, []byte(`{"fixture":"select","model":"fixture-b"}`)) {
		return 66
	}
	lines := bytes.Split(bytes.TrimSuffix(processTurnFixture, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 6 {
		return 67
	}
	if scenario == "large" {
		var message map[string]any
		if json.Unmarshal(lines[1], &message) != nil {
			return 68
		}
		message["params"].(map[string]any)["item"].(map[string]any)["aggregatedOutput"] = "large-unprojected-marker" + strings.Repeat("x", 5<<20)
		lines[1], err = json.Marshal(message)
		if err != nil {
			return 69
		}
	}
	if scenario == "early-eof" || scenario == "truncated" || scenario == "cancel" {
		lines = lines[:2] // A started turn and observed failed tool, no completion.
	}
	batch := append(bytes.Join(lines, []byte{'\n'}), '\n')
	if scenario == "truncated" {
		batch = append(batch, []byte(`{"method":"turn/completed"`)...)
	}
	if _, err := os.Stdout.Write(batch); err != nil {
		return 70
	}
	if scenario == "cancel" {
		// The parent cancels after consuming the first event. No sleeps or timer
		// assumptions are needed, and the fixture creates no descendants.
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			return 71
		}
	}
	return 0
}

func TestHarnessProcessFixtureTransport(t *testing.T) {
	for _, scenario := range []string{"complete", "large", "early-eof", "truncated", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			// Never inherit the parent's login/config/API environment.
			t.Setenv("HARNESS_PARENT_SENTINEL", "synthetic-must-not-inherit")
			home := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, executable, "-test.run=^TestHarnessSyntheticProcess$")
			child.Dir = home
			child.Env = []string{
				"HARNESS_SYNTHETIC_CHILD=" + scenario, "HOME=" + home,
				"USERPROFILE=" + home, "TMPDIR=" + home, "TMP=" + home, "TEMP=" + home,
				"GOMAXPROCS=2",
			}
			stdin, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			stderr, err := child.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err = child.Start(); err != nil {
				t.Fatal(err)
			}
			var waitOnce sync.Once
			var waitErr error
			wait := func() error {
				waitOnce.Do(func() { waitErr = child.Wait() })
				return waitErr
			}
			t.Cleanup(func() {
				cancel()
				_ = stdin.Close()
				_ = stdout.Close()
				_ = stderr.Close()
				_ = wait()
			})

			queue, err := NewEventQueue(1) // Exercise minimum capacity across control events.
			if err != nil {
				t.Fatal(err)
			}
			reducer := offlineTurn(t)
			completion, err := NewTurnCompletion(TurnEnvelope{SessionName: "synthetic", Incarnation: "generation-1", NativeID: "thread-1", TurnID: "turn-1"})
			if err != nil {
				t.Fatal(err)
			}
			writer := NewFrameWriter(stdin)
			var output bytes.Buffer
			var events []Event
			firstEvent := make(chan struct{})
			consumerDone := make(chan error, 1)
			go func() {
				out := NewFrameWriter(&output)
				for {
					event, err := queue.Pop(ctx)
					if err != nil {
						consumerDone <- err
						return
					}
					events = append(events, event)
					if len(events) == 1 {
						close(firstEvent)
					}
					if err = out.WriteJSON(event); err != nil {
						consumerDone <- err
						return
					}
				}
			}()
			var pages []CodexModelPage
			var frameSizes []int
			streamsDone := make(chan error, 1)
			go func() {
				streamsDone <- RunStreams(ctx, stdout, stderr, func(ctx context.Context, line []byte) error {
					frameSizes = append(frameSizes, len(line))
					if len(pages) < 2 {
						id, cursor := "list-1", ""
						if len(pages) == 1 {
							id, cursor = "list-2", "page-two"
						}
						pages = append(pages, CodexModelPage{RequestID: id, Cursor: cursor, Response: bytes.Clone(line)})
						if len(pages) == 2 {
							catalog, err := ParseCodexModelCatalog(pages)
							if err != nil {
								return err
							}
							model, err := catalog.Select("fixture-b")
							if err != nil {
								return err
							}
							// A test-control message, not a native start/turn request.
							return writer.WriteJSON(map[string]string{"fixture": "select", "model": model})
						}
						return nil
					}
					projection, err := reducer.Apply(line, projectionTime)
					if err != nil {
						return err
					}
					for _, event := range projection.Events {
						if err = completion.Forward(event); err != nil {
							return err
						}
						if err = queue.Push(ctx, event); err != nil {
							return err
						}
					}
					return nil
				})
			}()
			if err = writer.WriteJSON(map[string]string{"fixture": "catalog"}); err != nil {
				t.Fatal(err)
			}
			if scenario == "cancel" {
				select {
				case <-firstEvent:
					cancel()
				case <-ctx.Done():
					t.Fatal("fixture never produced its initial event")
				}
			}
			streamErr := <-streamsDone
			if scenario != "cancel" {
				// Every submitted turn closes exactly once: the native completion
				// passes through above, or the stream ended mid-turn and the driver
				// owes one completion with outcome unknown.
				owed, finishErr := completion.Finish(projectionTime)
				if finishErr != nil {
					t.Fatal(finishErr)
				}
				if owed.Type != "" {
					if err = queue.Push(ctx, owed); err != nil {
						t.Fatal(err)
					}
				}
			}
			queue.Close()
			consumerErr := <-consumerDone
			if len(pages) != 2 {
				t.Fatal("catalog handshake incomplete")
			}
			if scenario == "cancel" {
				if !errors.Is(streamErr, context.Canceled) || !errors.Is(consumerErr, context.Canceled) {
					t.Fatalf("cancellation did not release stream and queue: %v %v", streamErr, consumerErr)
				}
				if err = wait(); err == nil {
					t.Fatal("canceled synthetic child unexpectedly completed normally")
				}
			} else {
				if err = wait(); err != nil {
					t.Fatal("synthetic child failed:", err)
				}
				if !errors.Is(consumerErr, io.EOF) {
					t.Fatal(consumerErr)
				}
				if scenario == "truncated" {
					if !errors.Is(streamErr, ErrTruncatedLine) {
						t.Fatal("truncation not refused:", streamErr)
					}
				} else if streamErr != nil {
					t.Fatal(streamErr)
				}
			}
			if scenario == "complete" || scenario == "large" {
				if !bytes.Equal(output.Bytes(), processEventFixture) {
					t.Fatal("transport lost, altered or reordered golden events")
				}
				if len(frameSizes) != 8 {
					t.Fatalf("lost buffered frames: got %d", len(frameSizes))
				}
				if scenario == "large" && frameSizes[3] < 5<<20 {
					t.Fatal("large-frame branch did not exercise a 5 MiB line")
				}
			} else {
				if scenario == "cancel" {
					if len(events) != 1 || events[0].Type != "tool.activity" {
						t.Fatal("cancellation invented or lost events")
					}
				} else {
					if len(events) != 2 || events[0].Type != "tool.activity" || events[1].Type != "turn.completed" {
						t.Fatalf("mid-turn end did not close the turn exactly once: %+v", events)
					}
					var completed Completed
					if err = json.Unmarshal(events[1].Data, &completed); err != nil {
						t.Fatal(err)
					}
					if events[1].Source != "driver" || events[1].Fidelity != "derived" || completed.Outcome != "unknown" || completed.ToolErrors != 1 {
						t.Fatalf("mid-turn completion claimed an outcome: %+v %+v", events[1], completed)
					}
				}
			}
			if bytes.Contains(output.Bytes(), []byte("stderr-only-marker")) || bytes.Contains(output.Bytes(), []byte("large-unprojected-marker")) {
				t.Fatal("unprojected detail escaped into events")
			}
		})
	}
}
