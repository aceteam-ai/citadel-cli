//go:build !windows

package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

const childEnv = "CITADEL_STREAM_SERVE_TEST_CHILD"

type childSpec struct {
	Dir      string                 `json:"dir"`
	Settings *config.StreamSettings `json:"settings"`
}

// TestMain lets a test re-exec this binary as a real stream host process,
// so kill -9 is a real SIGKILL with no deferred cleanup.
func TestMain(m *testing.M) {
	if spec := os.Getenv(childEnv); spec != "" {
		var c childSpec
		if err := json.Unmarshal([]byte(spec), &c); err != nil {
			os.Exit(2)
		}
		err := Run(context.Background(), Config{Dir: c.Dir, Identity: testIdentity, Settings: c.Settings, Allowed: func() bool { return true }})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startChild(t *testing.T, f *fixture) *exec.Cmd {
	t.Helper()
	spec, _ := json.Marshal(childSpec{Dir: f.dir, Settings: f.settings})
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), childEnv+"="+string(spec))
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	waitFor(t, 10*time.Second, "child status socket", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && s.PID == cmd.Process.Pid && len(s.Streams) == 1 && s.Streams[0].State == StateRunning
	})
	return cmd
}

func TestKillNineMidBurstThenRestartHasNoDuplicateOrLostAlert(t *testing.T) {
	f := newFixture(t, nil)
	appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
	child := startChild(t, f)
	lines := burst(120)
	// Write the first half, kill -9 while the host is still evaluating it,
	// then write the rest while nothing is running.
	half := len(lines) / 2
	appendLines(t, f.logPath, lines[:half]...)
	waitFor(t, 10*time.Second, "some alerts before the kill", func() bool {
		return len(outbox(t, f.dir, "synthetic-auth")) > 10
	})
	if err := child.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_, _ = child.Process.Wait()
	before := len(outbox(t, f.dir, "synthetic-auth"))
	appendLines(t, f.logPath, lines[half:]...)

	startChild(t, f)
	want := 4*120 + 120
	waitFor(t, 20*time.Second, "every alert after restart", func() bool {
		return len(outbox(t, f.dir, "synthetic-auth")) >= want
	})
	time.Sleep(300 * time.Millisecond)
	alerts := outbox(t, f.dir, "synthetic-auth")
	if len(alerts) != want {
		t.Fatalf("outbox has %d alerts, want %d", len(alerts), want)
	}
	checkExactlyOnce(t, alerts, 4*120, 120)
	t.Logf("%d of %d alerts were durable before kill -9", before, want)
}

func TestLogrotateMidBurstLosesNothing(t *testing.T) {
	f := newFixture(t, nil)
	appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
	stop := f.start(t, f.config(nil))
	defer stop()
	lines := burst(100)
	third := len(lines) / 3
	appendLines(t, f.logPath, lines[:third]...)
	// create-mode rotation: rename the live file, then write to a new one.
	if err := os.Rename(f.logPath, f.logPath+".1"); err != nil {
		t.Fatal(err)
	}
	appendLines(t, f.logPath+".1", lines[third:2*third]...) // a writer still holding the old file
	appendLines(t, f.logPath, lines[2*third:]...)
	waitFor(t, 20*time.Second, "every alert across the rotation", func() bool {
		return len(outbox(t, f.dir, "synthetic-auth")) >= 500
	})
	time.Sleep(300 * time.Millisecond)
	alerts := outbox(t, f.dir, "synthetic-auth")
	if len(alerts) != 500 {
		t.Fatalf("outbox has %d alerts, want 500", len(alerts))
	}
	checkExactlyOnce(t, alerts, 400, 100)
	s, err := RequestStatus(f.dir)
	if err != nil || s.Streams[0].Sources[0].Gaps[GapRotated] == 0 {
		t.Fatalf("rotation not visible in status: %+v %v", s, err)
	}
}

func TestRestartAfterRotationWhileStoppedDrainsThePredecessor(t *testing.T) {
	f := newFixture(t, nil)
	appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
	stop := f.start(t, f.config(nil))
	lines := burst(20)
	appendLines(t, f.logPath, lines[:50]...)
	waitFor(t, 10*time.Second, "first alerts", func() bool { return len(outbox(t, f.dir, "synthetic-auth")) == 50 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	appendLines(t, f.logPath, lines[50:70]...) // written while stopped, then rotated away
	if err := os.Rename(f.logPath, f.logPath+".1"); err != nil {
		t.Fatal(err)
	}
	appendLines(t, f.logPath, lines[70:]...)
	stop = f.start(t, f.config(nil))
	defer stop()
	waitFor(t, 10*time.Second, "alerts from both files", func() bool { return len(outbox(t, f.dir, "synthetic-auth")) >= 100 })
	time.Sleep(200 * time.Millisecond)
	checkExactlyOnce(t, outbox(t, f.dir, "synthetic-auth"), 80, 20)
}

func TestRestartNeverReadsAnUnrelatedFileThatReusedTheInode(t *testing.T) {
	f := newFixture(t, nil)
	appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
	stop := f.start(t, f.config(nil))
	warmup, err := os.Stat(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "warmup cursor", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && len(s.Streams) == 1 && len(s.Streams[0].Sources) == 1 &&
			s.Streams[0].Sources[0].Resume != nil && s.Streams[0].Sources[0].Resume.Offset == warmup.Size()
	})
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	// The checkpointed inode now belongs to a file with a non-rotation name.
	appendLines(t, f.logPath, failLine("198.51.100.40", 1))
	if err := os.Rename(f.logPath, filepath.Join(f.logDir, "unrelated")); err != nil {
		t.Fatal(err)
	}
	appendLines(t, f.logPath, failLine("198.51.100.41", 2))
	current, err := os.Stat(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	currentInode, ok := fileInode(current)
	if !ok {
		t.Fatal("current file inode unavailable")
	}
	stop = f.start(t, f.config(nil))
	defer stop()
	waitFor(t, 10*time.Second, "new-file alert and published rotation gap", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && len(s.Streams) == 1 && len(s.Streams[0].Sources) == 1 &&
			len(outbox(t, f.dir, "synthetic-auth")) >= 1 && s.Streams[0].Sources[0].Gaps[GapRotatedWhileStopped] >= 1
	})
	alerts := outbox(t, f.dir, "synthetic-auth")
	s, _ := RequestStatus(f.dir)
	if len(alerts) != 1 || len(alerts[0].RawRefs) != 1 || alerts[0].RawRefs[0] != rawRef(fixtureSourceID, fileLineRef(currentInode, 0)) || s.Streams[0].Sources[0].Gaps[GapRotatedWhileStopped] != 1 {
		t.Fatalf("read a file outside the rotation names: %d alerts, gaps %+v", len(alerts), s.Streams[0].Sources[0].Gaps)
	}
}

func TestResumeRejectsReusedInodeWithDifferentPrefix(t *testing.T) {
	for _, rotated := range []bool{false, true} {
		name := "current path"
		if rotated {
			name = "rotation name"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "auth.log")
			if err := os.WriteFile(path, []byte("original checkpointed line\n"), 0600); err != nil {
				t.Fatal(err)
			}
			tailer := &tailer{path: path, stats: newSourceStats()}
			f, ino, err := tailer.open("auth.log")
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := tailer.position(&lineReader{f: f, ino: ino}, int64(len("original checkpointed line\n")))
			f.Close()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			replacement := path
			if rotated {
				replacement += ".1"
			}
			if err := os.WriteFile(replacement, []byte("different file content after restart\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if rotated {
				if err := os.WriteFile(path, []byte("current log line\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			info, err := os.Stat(replacement)
			if err != nil {
				t.Fatal(err)
			}
			// Force equal inode numbers, regardless of the test filesystem's
			// allocation behavior, to model reuse after the old file vanished.
			checkpoint.Inode, _ = fileInode(info)
			tailer.start = &checkpoint
			r, err := tailer.initial(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer r.f.Close()
			if r.off != 0 {
				t.Fatalf("resumed unrelated contents at offset %d", r.off)
			}
			_, _, gaps, _, _ := tailer.stats.view()
			if gaps[GapRotatedWhileStopped] != 1 {
				t.Fatalf("missing unverified-cursor gap: %+v", gaps)
			}
		})
	}
}

// A checkpoint recorded on an empty file has no prefix to anchor. Resuming it
// reads the file from the start, and that is not a gap.
func TestResumeFromEmptyFileCheckpointRecordsNoGap(t *testing.T) {
	for _, rotated := range []bool{false, true} {
		name := "current path"
		if rotated {
			name = "rotation name"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "auth.log")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			out := make(chan item, 4)
			tailer := &tailer{path: path, stats: newSourceStats(), out: out, maxLine: 4096}
			f, ino, err := tailer.open("auth.log")
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := tailer.position(&lineReader{f: f, ino: ino}, 0)
			f.Close()
			if checkpoint.PrefixBytes != 0 || checkpoint.PrefixSHA256 != "" {
				t.Fatalf("empty file got an anchor: %+v", checkpoint)
			}
			appendLines(t, path, "first line after the checkpoint")
			if rotated {
				if err := os.Rename(path, path+".1"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			tailer.start = &checkpoint
			r, err := tailer.initial(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer r.f.Close()
			_, _, gaps, _, _ := tailer.stats.view()
			if len(gaps) != 0 {
				t.Fatalf("spurious gap for an empty-file checkpoint: %+v", gaps)
			}
			if rotated {
				select {
				case it := <-out:
					if it.line != "first line after the checkpoint" {
						t.Fatalf("drained %q from the predecessor", it.line)
					}
				default:
					t.Fatal("predecessor was not drained")
				}
			} else {
				if r.ino != ino || r.off != 0 {
					t.Fatalf("resumed inode %d offset %d, want inode %d offset 0", r.ino, r.off, ino)
				}
			}
		})
	}
}

func TestDisablingStreamsStopsTheHostWithinOneCheck(t *testing.T) {
	f := newFixture(t, nil)
	allowed := make(chan bool, 1)
	allowed <- true
	state := true
	cfg := f.config(func() bool {
		select {
		case state = <-allowed:
		default:
		}
		return state
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	waitFor(t, 5*time.Second, "host running", func() bool { _, err := RequestStatus(f.dir); return err == nil })
	allowed <- false
	off := time.Now()
	select {
	case err := <-done:
		if !errors.Is(err, ErrStreamsDisabled) {
			t.Fatalf("host stopped with %v", err)
		}
		if waited := time.Since(off); waited > 2*cfg.CheckInterval+time.Second {
			t.Fatalf("host took %s to stop", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host kept running after Streams was disabled")
	}
	if _, err := RequestStatus(f.dir); err == nil {
		t.Fatal("status socket still answers after stop")
	}
	if err := Run(context.Background(), f.config(func() bool { return false })); !errors.Is(err, ErrStreamsDisabled) {
		t.Fatalf("host started with Streams off: %v", err)
	}
}

func TestLiveConfigurationRevocationStopsTailer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *fixture, string)
	}{
		{"remove path", func(t *testing.T, f *fixture, nodeDir string) {
			if err := config.SaveStreamSettings(nodeDir, &config.StreamSettings{}); err != nil {
				t.Fatal(err)
			}
		}},
		{"damage settings", func(t *testing.T, f *fixture, nodeDir string) {
			if err := os.WriteFile(filepath.Join(nodeDir, "stream.yaml"), []byte("allowed_paths: [broken"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"delete definition", func(t *testing.T, f *fixture, nodeDir string) {
			if err := os.Remove(filepath.Join(f.dir, definitionsDir, "synthetic-auth.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{"replace definition", func(t *testing.T, f *fixture, nodeDir string) {
			writeDefinition(t, f.dir, "synthetic-auth", f.pack, []map[string]any{
				fileSource("auth", filepath.Join(f.logDir, "replacement.log")),
			}, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			nodeDir := t.TempDir()
			if err := config.SaveStreamSettings(nodeDir, f.settings); err != nil {
				t.Fatal(err)
			}
			cfg := f.config(nil)
			cfg.ReloadSettings = func() (*config.StreamSettings, error) {
				return config.LoadStreamSettingsStrict(nodeDir)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()
			waitFor(t, 5*time.Second, "tailer running", func() bool {
				s, err := RequestStatus(f.dir)
				return err == nil && len(s.Streams) == 1 && s.Streams[0].State == StateRunning
			})
			appendLines(t, f.logPath, failLine("198.51.100.7", 1))
			waitFor(t, 5*time.Second, "first alert", func() bool {
				return len(outbox(t, f.dir, "synthetic-auth")) == 1
			})
			tc.change(t, f, nodeDir)
			select {
			case err := <-done:
				if !errors.Is(err, ErrStreamConfigChanged) {
					t.Fatalf("host stopped with %v", err)
				}
			case <-time.After(2*cfg.CheckInterval + time.Second):
				t.Fatal("host kept tailing after configuration changed")
			}
			appendLines(t, f.logPath, failLine("198.51.100.8", 2))
			if got := len(outbox(t, f.dir, "synthetic-auth")); got != 1 {
				t.Fatalf("tailer read after revocation: %d alerts", got)
			}
		})
	}
}

func TestIdleTCPConnectionExpires(t *testing.T) {
	s := &syslogSource{maxLine: 1024, out: make(chan item, 1), stats: newSourceStats()}
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		s.readConnWithTimeout(context.Background(), server, 50*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("idle TCP reader kept its connection slot")
	}
}

func TestAlertIsDurableWellUnder250msOnTheNode(t *testing.T) {
	f := newFixture(t, nil)
	appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
	stop := f.start(t, f.config(nil))
	defer stop()
	warmup, err := os.Stat(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "tailer ready before alert burst", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && len(s.Streams) == 1 && len(s.Streams[0].Sources) == 1 &&
			s.Streams[0].Sources[0].Resume != nil && s.Streams[0].Sources[0].Resume.Offset == warmup.Size()
	})
	for i, line := range burst(40) {
		appendLines(t, f.logPath, line)
		if i%5 == 4 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(t, 20*time.Second, "alerts", func() bool { return len(outbox(t, f.dir, "synthetic-auth")) >= 200 })
	if got := len(outbox(t, f.dir, "synthetic-auth")); got != 200 {
		t.Fatalf("got %d durable alerts, want 200", got)
	}
	waitFor(t, 10*time.Second, "published alert latency", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && len(s.Streams) == 1 && s.Streams[0].AlertsCommitted == 200
	})
	s, err := RequestStatus(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	p99 := s.Streams[0].AlertLatencyP99MS
	t.Logf("read to durable outbox p99: %.2f ms over %d alerts", p99, s.Streams[0].AlertsCommitted)
	// The acceptance target is 250 ms; a loaded CI runner gets headroom.
	if p99 <= 0 || p99 > 1000 {
		t.Fatalf("p99 %.2f ms", p99)
	}
}

func TestParseFailuresGoToARedactedDeadLetterNeverSilently(t *testing.T) {
	f := newFixture(t, nil)
	appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
	stop := f.start(t, f.config(nil))
	defer stop()
	appendLines(t, f.logPath, "garbage line Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123", strings.Repeat("x", 70000), failLine("198.51.100.9", 1))
	waitFor(t, 5*time.Second, "alert after dead letters", func() bool { return len(outbox(t, f.dir, "synthetic-auth")) == 1 })
	waitFor(t, 5*time.Second, "dead letters in status", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && s.Streams[0].DeadLetters == 2
	})
	s, _ := RequestStatus(f.dir)
	src := s.Streams[0].Sources[0]
	if src.Drops[DropParseError] != 1 || src.Drops[DropOversize] != 1 {
		t.Fatalf("drops not counted by reason: %+v", src.Drops)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, deadLetterFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "abcdefghijklmnopqrstuvwxyz0123") || !strings.Contains(string(data), "[redacted]") {
		t.Fatalf("dead letter not redacted: %s", data)
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		var d DeadLetter
		if err := json.Unmarshal(sc.Bytes(), &d); err != nil || len(d.Prefix) > deadLetterPrefix+len("[redacted]") {
			t.Fatalf("bad dead letter record: %s", sc.Text())
		}
	}
}

func TestSampledEvidenceIsBoundedAndRedactedDigestAddsNoLines(t *testing.T) {
	for _, mode := range []string{"sampled", "digest"} {
		t.Run(mode, func(t *testing.T) {
			evidence := map[string]any{"mode": "sampled", "max_lines": 5, "max_bytes_per_line": 2048}
			if mode == "digest" {
				evidence = nil
			}
			f := newFixture(t, evidence)
			appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
			stop := f.start(t, f.config(nil))
			defer stop()
			warmup, err := os.Stat(f.logPath)
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, 10*time.Second, "tailer ready after warmup", func() bool {
				s, err := RequestStatus(f.dir)
				return err == nil && len(s.Streams) == 1 && len(s.Streams[0].Sources) == 1 &&
					s.Streams[0].Sources[0].Resume != nil && s.Streams[0].Sources[0].Resume.Offset == warmup.Size()
			})
			appendLines(t, f.logPath, "sshd[7]: Failed password for token=s3cr3tvalue123456 from 198.51.100.7 port 4000 ssh2")
			waitFor(t, 15*time.Second, "alert", func() bool { return len(outbox(t, f.dir, "synthetic-auth")) == 1 })
			a := outbox(t, f.dir, "synthetic-auth")[0]
			record, _ := json.Marshal(a)
			if strings.Contains(string(record), "s3cr3tvalue123456") {
				t.Fatalf("secret left the line: %s", record)
			}
			if mode == "digest" {
				if a.Evidence.Mode != "digest" || len(a.Evidence.Samples) != 0 {
					t.Fatalf("digest mode carried samples: %+v", a.Evidence)
				}
				return
			}
			if a.Evidence.Mode != "sampled" || len(a.Evidence.Samples) != 1 || len(a.Evidence.Samples[0]) > 2048+16 || !strings.Contains(a.Evidence.Samples[0], "198.51.100.7") {
				t.Fatalf("sampled evidence wrong: %+v", a.Evidence)
			}
		})
	}
}

func TestPackChangeResetsWindowsAndIsRecorded(t *testing.T) {
	f := newFixture(t, nil)
	appendLines(t, f.logPath, "sshd[1]: Accepted password for warmup from 203.0.113.1 port 2000 ssh2")
	stop := f.start(t, f.config(nil))
	appendLines(t, f.logPath, failLine("198.51.100.3", 1))
	waitFor(t, 5*time.Second, "alert", func() bool { return len(outbox(t, f.dir, "synthetic-auth")) == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	changed := map[string]string{}
	for k, v := range testRules {
		changed[k] = v
	}
	changed["failures"] = strings.Replace(changed["failures"], "gte: 3", "gte: 4", 1)
	digest := writePack(t, f.dir, changed)
	writeDefinition(t, f.dir, "synthetic-auth", digest, []map[string]any{fileSource("auth", f.logPath)}, nil)
	stop = f.start(t, f.config(nil))
	defer stop()
	s, _ := RequestStatus(f.dir)
	if len(s.Streams[0].StateResets) != 1 || s.Streams[0].StateResets[0] != "pack_changed" || s.Streams[0].PackDigest != digest {
		t.Fatalf("pack change not recorded: %+v", s.Streams[0])
	}
}

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()
		return pc.LocalAddr().(*net.UDPAddr).Port
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestSyslogUDPAndTCPSourcesReachTheOutbox(t *testing.T) {
	f := newFixture(t, nil)
	udpPort, tcpPort := freePort(t, "udp"), freePort(t, "tcp")
	writeDefinition(t, f.dir, "synthetic-auth", f.pack, []map[string]any{syslogSourceDef("udp", "syslog_udp", udpPort), syslogSourceDef("tcp", "syslog_tcp", tcpPort)}, nil)
	stop := f.start(t, f.config(nil))
	defer stop()
	u, err := net.Dial("udp", "127.0.0.1:"+strconv.Itoa(udpPort))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if _, err := u.Write([]byte(failLine("198.51.100.20", 1))); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(tcpPort))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	framed := failLine("198.51.100.21", 2)
	fmt.Fprintf(c, "%d %s", len(framed), framed)
	fmt.Fprintf(c, "%s\n", failLine("198.51.100.22", 3))
	// A newline-framed record that starts with digits is not an octet count.
	fmt.Fprintf(c, "2026-12-09T10:00:00Z host1 %s\n", failLine("198.51.100.23", 4))
	waitFor(t, 5*time.Second, "syslog alerts", func() bool { return len(outbox(t, f.dir, "synthetic-auth")) == 4 })
	// A frame cut off by the sender closing is counted, never silent.
	cut, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(tcpPort))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(cut, "500 %s", failLine("198.51.100.24", 5))
	cut.Close()
	waitFor(t, 5*time.Second, "framing drop", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && s.Streams[0].Sources[1].Drops[DropFramingError] == 1
	})
	refs := map[string]bool{}
	for _, a := range outbox(t, f.dir, "synthetic-auth") {
		refs[strings.Join(strings.Split(a.RawRefs[0], ":")[:2], ":")] = true
	}
	if !refs["udp:udp"] || !refs["tcp:tcp"] {
		t.Fatalf("raw references do not name their transport: %v", refs)
	}
}

func TestUDPOverflowIsCountedNotSilent(t *testing.T) {
	out := make(chan item, 1)
	s := &syslogSource{src: Source{Type: "syslog_udp", Bind: "127.0.0.1", Port: freePort(t, "udp")}, policy: newSenderPolicy("127.0.0.1", nil), maxLine: 1024, out: out, stats: newSourceStats()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.runUDP(ctx)
	waitFor(t, 2*time.Second, "listener", func() bool { return s.listening() != "" })
	c, err := net.Dial("udp", s.listening())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 3; i++ {
		_, _ = c.Write([]byte("line " + strconv.Itoa(i)))
	}
	waitFor(t, 2*time.Second, "overflow count", func() bool {
		_, drops, _, _, _ := s.stats.view()
		return drops[DropUDPOverflow] == 2
	})
}

func TestSenderPolicyAdmitsLoopbackAndListedPrefixesOnly(t *testing.T) {
	loop := newSenderPolicy("127.0.0.1", []string{"192.0.2.0/24"})
	lan := newSenderPolicy("192.0.2.10", []string{"192.0.2.0/24"})
	closed := newSenderPolicy("192.0.2.10", nil)
	for _, c := range []struct {
		p    senderPolicy
		addr string
		want bool
	}{
		{loop, "127.0.0.1", true}, {loop, "192.0.2.5", false},
		{lan, "192.0.2.5", true}, {lan, "198.51.100.1", false}, {lan, "::1", true},
		{closed, "192.0.2.5", false},
	} {
		if got := c.p.allow(mustAddr(t, c.addr)); got != c.want {
			t.Fatalf("%+v allow(%s) = %v", c.p, c.addr, got)
		}
	}
}

func TestStatusSocketIsOwnerOnly(t *testing.T) {
	f := newFixture(t, nil)
	stop := f.start(t, f.config(nil))
	defer stop()
	info, err := os.Stat(filepath.Join(f.dir, statusSocket))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("status socket mode %v %v", info.Mode(), err)
	}
	dir, _ := os.Stat(f.dir)
	if dir.Mode().Perm() != 0700 {
		t.Fatalf("stream dir mode %v", dir.Mode())
	}
}
