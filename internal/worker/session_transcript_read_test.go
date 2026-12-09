package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	redisclient "github.com/aceteam-ai/citadel-cli/internal/redis"
	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

const (
	transcriptSession = "11111111-2222-4333-8444-555555555555"
	transcriptCanary  = "CANARY-transcript-body-9f3c1e7a"
)

// transcriptSrc is a synthetic transcript file held in memory.
type transcriptSrc struct {
	b       []byte
	sizeErr error
}

func (s *transcriptSrc) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(s.b)) {
		return 0, io.EOF
	}
	n := copy(p, s.b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (s *transcriptSrc) Size() (int64, error) { return int64(len(s.b)), s.sizeErr }

func transcriptLine(i int, role, text, version string) string {
	raw, _ := json.Marshal(map[string]any{
		"type": role, "uuid": fmt.Sprintf("uuid-%d", i),
		"timestamp": time.Date(2026, 11, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339), "version": version,
		"message": map[string]any{"id": fmt.Sprintf("msg-%d", i), "role": role, "content": []map[string]any{{"type": "text", "text": text}}},
	})
	return string(raw) + "\n"
}

// transcriptBody is n turns alternating user and assistant.
func transcriptBody(n int, text func(i int) string) []byte {
	var b strings.Builder
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		b.WriteString(transcriptLine(i, role, text(i), "2.1.332"))
	}
	return []byte(b.String())
}

type transcriptEnv struct {
	lane        *laneEnv
	tmux        *laneFakeTmux
	src         *transcriptSrc
	resolveE    error
	openE       error
	mu          sync.Mutex
	resolved    int
	resolvedFor []string
	opened      []string
	audit       []string
}

func newTranscriptEnv(body []byte) *transcriptEnv {
	return &transcriptEnv{lane: &laneEnv{shell: true, set: true, available: true}, tmux: &laneFakeTmux{}, src: &transcriptSrc{b: body}}
}

func (e *transcriptEnv) handler() *SessionTranscriptReadHandler {
	return NewSessionTranscriptReadHandler(SessionTranscriptConfig{
		OrgID: "org", NodeID: "42",
		Gate: jobs.ShellGate{
			Enabled: func() bool { return e.lane.shell },
			State: func() (jobs.PasscodeState, error) {
				return jobs.PasscodeState{Set: e.lane.set, Check: func(pin string) jobs.PasscodeVerdict {
					if pin == lanePasscode {
						return jobs.PasscodeMatch
					}
					return jobs.PasscodeMismatch
				}}, nil
			},
			Throttle: jobs.NewPasscodeThrottle(),
		},
		Binding: &laneop.Service{
			Exec: e.tmux.exec,
			BoundProcess: func(_ context.Context, panePID string, identity laneop.BoundIdentity) bool {
				return panePID == "1234" && identity.TmuxServerPID == "800" &&
					identity.HarnessPID == "1235" && identity.HarnessStart == "91234"
			},
		},
		Resolve: func(_ context.Context, panePID, serverPID, harnessPID string) (string, string, error) {
			e.mu.Lock()
			e.resolvedFor = append(e.resolvedFor, harnessPID)
			e.mu.Unlock()
			e.mu.Lock()
			defer e.mu.Unlock()
			e.resolved++
			if e.resolveE != nil {
				return "", "", e.resolveE
			}
			if panePID != "1234" || serverPID != "800" {
				return "", "", ErrSessionUnbound
			}
			return "claude", transcriptSession, nil
		},
		Open: func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
			e.mu.Lock()
			e.opened = append(e.opened, harness+":"+id)
			e.mu.Unlock()
			if e.openE != nil {
				return nil, nil, e.openE
			}
			r, err := sessiontranscript.NewReader(harness, id, e.src)
			return r, func() error { return nil }, err
		},
		Available: func() bool { return e.lane.available },
		Audit: func(format string, args ...any) {
			e.mu.Lock()
			e.audit = append(e.audit, fmt.Sprintf(format, args...))
			e.mu.Unlock()
		},
	})
}

func transcriptJob(extra map[string]any) *Job {
	job := laneJob(extra)
	job.Type = JobTypeSessionTranscriptRead
	return job
}

func execTranscript(t *testing.T, h *SessionTranscriptReadHandler, job *Job) (map[string]any, string) {
	t.Helper()
	result, err := h.Execute(context.Background(), job, nil)
	if err != nil {
		return nil, refusalOf(t, err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("unexpected result %+v", result)
	}
	return result.Output, ""
}

func marshaledSize(t *testing.T, out map[string]any) int {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw)
}

func turnsOf(out map[string]any) []map[string]any {
	raw, _ := out["turns"].([]any)
	turns := make([]map[string]any, 0, len(raw))
	for _, turn := range raw {
		turns = append(turns, turn.(map[string]any))
	}
	return turns
}

func turnTexts(out map[string]any) []string {
	var texts []string
	for _, turn := range turnsOf(out) {
		texts = append(texts, turn["text"].(string))
	}
	return texts
}

func TestSessionTranscriptReadAdvertisement(t *testing.T) {
	env := newTranscriptEnv(nil)
	h := env.handler()
	if !h.CanHandle(JobTypeSessionTranscriptRead) || h.CanHandle(JobTypeLaneOperation) {
		t.Fatal("not advertised with the gates wired and shell on")
	}
	env.lane.shell = false
	if h.CanHandle(JobTypeSessionTranscriptRead) || h.RefusalFor(JobTypeSessionTranscriptRead).Reason != jobs.ReasonShellDisabled {
		t.Fatal("advertised with shell off")
	}
	env.lane.shell, env.lane.available = true, false
	if h.CanHandle(JobTypeSessionTranscriptRead) || h.RefusalFor(JobTypeSessionTranscriptRead).Reason != "capability_unavailable" {
		t.Fatal("advertised without tmux")
	}
	if h.RefusalFor(JobTypeShellCommand) != nil {
		t.Fatal("refusal evidence for another type")
	}
	found := false
	for _, kind := range allKnownJobTypes {
		found = found || kind == JobTypeSessionTranscriptRead
	}
	if !found {
		t.Fatal("not in the known job types")
	}
	for _, cfg := range []func(*SessionTranscriptConfig){
		func(c *SessionTranscriptConfig) { c.Resolve = nil },
		func(c *SessionTranscriptConfig) { c.Open = nil },
		func(c *SessionTranscriptConfig) { c.Binding = nil },
		func(c *SessionTranscriptConfig) { c.Gate.Throttle = nil },
		func(c *SessionTranscriptConfig) { c.NodeID = "" },
	} {
		env := newTranscriptEnv(nil)
		c := env.handler().cfg
		cfg(&c)
		if NewSessionTranscriptReadHandler(c).CanHandle(JobTypeSessionTranscriptRead) {
			t.Fatal("advertised with a missing dependency")
		}
	}
}

func TestSessionTranscriptReadRefusalsReadNothing(t *testing.T) {
	body := transcriptBody(4, func(i int) string { return fmt.Sprintf("turn %d %s", i, transcriptCanary) })
	cases := []struct {
		name   string
		mutate func(*transcriptEnv, *Job)
		want   string
		// tmuxFree means the refusal must come before any tmux call.
		tmuxFree bool
	}{
		{"unbound session", func(e *transcriptEnv, _ *Job) { e.resolveE = ErrSessionUnbound }, "session_not_bound", false},
		{"unobserved pane", func(_ *transcriptEnv, j *Job) { j.Payload["tmux_server_pid"] = "801" }, "binding_mismatch", false},
		{"pane pid changed", func(e *transcriptEnv, _ *Job) { e.tmux.pid = "5678" }, "binding_mismatch", false},
		{"tmux session changed", func(e *transcriptEnv, _ *Job) { e.tmux.session = "$9" }, "binding_mismatch", false},
		{"harness restarted", func(_ *transcriptEnv, j *Job) { j.Payload["harness_start"] = "99999" }, "binding_mismatch", false},
		{"harness pid changed", func(_ *transcriptEnv, j *Job) { j.Payload["harness_pid"] = "4321" }, "binding_mismatch", false},
		{"caller path", func(_ *transcriptEnv, j *Job) { j.Payload["path"] = "/etc/passwd" }, "caller_selector_refused", false},
		{"caller transcript path", func(_ *transcriptEnv, j *Job) { j.Payload["transcript_path"] = "/home/u/.claude/x.jsonl" }, "caller_selector_refused", false},
		{"caller harness session", func(_ *transcriptEnv, j *Job) { j.Payload["thread_id"] = transcriptSession }, "caller_selector_refused", false},
		{"caller harness", func(_ *transcriptEnv, j *Job) { j.Payload["harness"] = "claude" }, "caller_selector_refused", false},
		{"harness uuid as tmux session", func(_ *transcriptEnv, j *Job) { j.Payload["session_id"] = transcriptSession }, "invalid_request", false},
		{"unknown key", func(_ *transcriptEnv, j *Job) { j.Payload["operation"] = "capture" }, "invalid_request", false},
		{"other stream", func(_ *transcriptEnv, j *Job) { j.SourceQueue = "jobs:v1:shell:org_org" }, "stream_mismatch", true},
		{"other node stream", func(_ *transcriptEnv, j *Job) { j.SourceQueue = "jobs:v1:shell:org_org:node:43" }, "stream_mismatch", true},
		{"not a redis source", func(_ *transcriptEnv, j *Job) { j.Source = "websocket" }, "stream_mismatch", true},
		{"other node id", func(_ *transcriptEnv, j *Job) { j.Payload["node_id"] = "43" }, "node_mismatch", true},
		{"other target node", func(_ *transcriptEnv, j *Job) { j.Payload["target_node"] = "43" }, "node_mismatch", true},
		{"shell off", func(e *transcriptEnv, _ *Job) { e.lane.shell = false }, jobs.ReasonShellDisabled, true},
		{"wrong passcode", func(_ *transcriptEnv, j *Job) { j.Payload["passcode"] = "0000" }, jobs.ReasonPasscodeInvalid, true},
		{"no passcode set", func(e *transcriptEnv, _ *Job) { e.lane.set = false }, jobs.ReasonPasscodeNotSet, true},
		{"bad cursor", func(_ *transcriptEnv, j *Job) { j.Payload["cursor"] = "t1.0.l.zzzz" }, "cursor_invalid", false},
		{"cursor of another session", func(_ *transcriptEnv, j *Job) { j.Payload["cursor"] = "t1.40.l.00000000" }, "cursor_invalid", false},
		{"newer without cursor", func(_ *transcriptEnv, j *Job) { j.Payload["direction"] = "newer" }, "cursor_invalid", false},
		{"bad direction", func(_ *transcriptEnv, j *Job) { j.Payload["direction"] = "sideways" }, "invalid_request", false},
		{"too many turns", func(_ *transcriptEnv, j *Job) { j.Payload["max_turns"] = "51" }, "invalid_bound", false},
		{"too many bytes", func(_ *transcriptEnv, j *Job) { j.Payload["max_bytes"] = "65537" }, "invalid_bound", false},
		{"zero bytes", func(_ *transcriptEnv, j *Job) { j.Payload["max_bytes"] = "0" }, "invalid_bound", false},
		{"non canonical bound", func(_ *transcriptEnv, j *Job) { j.Payload["max_turns"] = "05" }, "invalid_bound", false},
		{"missing lane", func(_ *transcriptEnv, j *Job) { delete(j.Payload, "lane") }, "invalid_request", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTranscriptEnv(body)
			job := transcriptJob(nil)
			tc.mutate(env, job)
			out, reason := execTranscript(t, env.handler(), job)
			if out != nil || reason != tc.want {
				t.Fatalf("got reason %q output %v, want %q", reason, out, tc.want)
			}
			// A cursor is only checked against the file itself, so that one
			// refusal happens after the open. It still returns nothing.
			if len(env.opened) != 0 && tc.name != "cursor of another session" {
				t.Fatalf("a refused job opened a transcript: %v", env.opened)
			}
			if tc.tmuxFree && (len(env.tmux.calls) != 0 || env.resolved != 0) {
				t.Fatalf("an early refusal touched tmux or the resolver: %v", env.tmux.calls)
			}
			for _, line := range env.audit {
				if strings.Contains(line, transcriptCanary) || !strings.Contains(line, "status=refused:"+tc.want) {
					t.Fatalf("audit line %q", line)
				}
			}
		})
	}
}

// A binding that changes after the file was read discards the page.
func TestSessionTranscriptReadRechecksBindingAfterRead(t *testing.T) {
	env := newTranscriptEnv(transcriptBody(4, func(i int) string { return transcriptCanary }))
	env.tmux.changePIDAfterFirstRead = true
	out, reason := execTranscript(t, env.handler(), transcriptJob(nil))
	if out != nil || reason != "binding_mismatch" {
		t.Fatalf("binding changed mid-read: out=%v reason=%q", out, reason)
	}
	if len(env.opened) != 1 {
		t.Fatal("test did not reach the read")
	}
}

func TestSessionTranscriptReadReturnsBoundedPages(t *testing.T) {
	big := strings.Repeat("a", 3000)
	env := newTranscriptEnv(transcriptBody(200, func(i int) string { return fmt.Sprintf("%d:%s", i, big) }))
	h := env.handler()

	out, reason := execTranscript(t, h, transcriptJob(nil))
	if reason != "" {
		t.Fatal(reason)
	}
	turns := turnsOf(out)
	if len(turns) == 0 || len(turns) > sessiontranscript.MaxPageTurns {
		t.Fatalf("%d turns", len(turns))
	}
	if size := marshaledSize(t, out); size > sessiontranscript.MaxPageBytes {
		t.Fatalf("result is %d bytes, over the 64 KiB page", size)
	}
	if out["adapter_version"] != "claude/1" || out["degraded"] != false || out["start_reached"] != false || out["next_cursor"] == "" {
		t.Fatalf("envelope %v", out)
	}
	if index, ok := out["index"].(map[string]any); !ok || index["adapter_version"] != "claude/1" {
		t.Fatal("first page carries no index")
	}
	if !strings.HasPrefix(turns[len(turns)-1]["text"].(string), "199:") {
		t.Fatal("first page is not the newest turns")
	}
	// A caller cannot raise the caps.
	for key, value := range map[string]string{"max_turns": "51", "max_bytes": "65537"} {
		if _, reason := execTranscript(t, h, transcriptJob(map[string]any{key: value})); reason != "invalid_bound" {
			t.Fatalf("%s=%s accepted", key, value)
		}
	}
	// A caller can lower them.
	out, _ = execTranscript(t, h, transcriptJob(map[string]any{"max_turns": "3"}))
	if len(turnsOf(out)) != 3 {
		t.Fatal("max_turns not honored")
	}
	out, _ = execTranscript(t, h, transcriptJob(map[string]any{"max_bytes": "8192"}))
	if size := marshaledSize(t, out); size > 8192 {
		t.Fatalf("max_bytes=8192 returned %d bytes", size)
	}
	if len(turnsOf(out)) == 0 {
		t.Fatal("a small page returned no turns")
	}

	// Walking older never repeats a turn and ends at the start of the file.
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		extra := map[string]any{"direction": "older"}
		if cursor != "" {
			extra["cursor"] = cursor
		}
		out, reason := execTranscript(t, h, transcriptJob(extra))
		if reason != "" {
			t.Fatal(reason)
		}
		if size := marshaledSize(t, out); size > sessiontranscript.MaxPageBytes {
			t.Fatalf("page %d is %d bytes", pages, size)
		}
		for _, text := range turnTexts(out) {
			if seen[text] {
				t.Fatalf("turn repeated across pages: %.20s", text)
			}
			seen[text] = true
		}
		pages++
		if out["start_reached"] == true {
			break
		}
		cursor = out["next_cursor"].(string)
		if cursor == "" || pages > 50 {
			t.Fatal("paging did not terminate")
		}
	}
	if len(seen) != 200 {
		t.Fatalf("saw %d of 200 turns", len(seen))
	}

	// Newer returns turns appended after a page was read.
	first, _ := execTranscript(t, h, transcriptJob(nil))
	env.src.b = append(env.src.b, transcriptLine(900, "assistant", "appended later", "2.1.332")...)
	out, reason = execTranscript(t, h, transcriptJob(map[string]any{"direction": "newer", "cursor": first["newer_cursor"]}))
	if reason != "" || strings.Join(turnTexts(out), ",") != "appended later" {
		t.Fatalf("newer page %v reason %q", turnTexts(out), reason)
	}
	if _, present := out["index"]; present {
		t.Fatal("a continuation page carries an index")
	}
}

func TestSessionTranscriptReadFlagsPartialAndDegradedPages(t *testing.T) {
	// A turn over the per-turn cap is cut and flagged.
	env := newTranscriptEnv([]byte(transcriptLine(1, "assistant", strings.Repeat("x", sessiontranscript.MaxTurnTextBytes*2), "2.1.332")))
	out, _ := execTranscript(t, env.handler(), transcriptJob(nil))
	turns := turnsOf(out)
	if out["truncated"] != true || len(turns) != 1 || turns[0]["truncated"] != true || len(turns[0]["text"].(string)) > sessiontranscript.MaxTurnTextBytes+len(sessiontranscript.TruncationMarker) {
		t.Fatalf("oversized turn not cut and flagged: truncated=%v", out["truncated"])
	}
	// An unsupported harness version still returns turns, flagged degraded.
	env = newTranscriptEnv([]byte(transcriptLine(1, "user", "hello", "9.0.0")))
	out, _ = execTranscript(t, env.handler(), transcriptJob(nil))
	if out["degraded"] != true || out["degraded_reason"] != sessiontranscript.ReasonVersion || len(turnTexts(out)) != 1 {
		t.Fatalf("degraded page %v", out)
	}
	// An empty or not yet written file is an empty page with its start reached.
	env = newTranscriptEnv(nil)
	out, reason := execTranscript(t, env.handler(), transcriptJob(nil))
	if reason != "" || len(turnsOf(out)) != 0 || out["start_reached"] != true {
		t.Fatalf("empty page %v %q", out, reason)
	}
	raw, _ := json.Marshal(out)
	if !strings.Contains(string(raw), `"turns":[]`) {
		t.Fatal("empty turns serialize as null")
	}
}

// A reader failure is a typed refusal, never a partial body.
func TestSessionTranscriptReadReaderErrorsAreTyped(t *testing.T) {
	body := transcriptBody(3, func(int) string { return transcriptCanary })
	for name, mutate := range map[string]func(*transcriptEnv){
		"not found":        func(e *transcriptEnv) { e.openE = sessiontranscript.ErrNotFound },
		"ambiguous":        func(e *transcriptEnv) { e.openE = sessiontranscript.ErrAmbiguous },
		"refused":          func(e *transcriptEnv) { e.openE = sessiontranscript.ErrRefused },
		"unreadable":       func(e *transcriptEnv) { e.src.sizeErr = errors.New("disk error " + transcriptCanary) },
		"resolver failure": func(e *transcriptEnv) { e.resolveE = errors.New("inventory failed " + transcriptCanary) },
	} {
		t.Run(name, func(t *testing.T) {
			env := newTranscriptEnv(body)
			mutate(env)
			result, err := env.handler().Execute(context.Background(), transcriptJob(nil), nil)
			if result != nil || refusalOf(t, err) != "transcript_unavailable" {
				t.Fatalf("result %v err %v", result, err)
			}
			if strings.Contains(err.Error(), transcriptCanary) {
				t.Fatal("error text carries reader detail")
			}
		})
	}
}

// The conversation text appears in the result and nowhere the node keeps.
func TestSessionTranscriptReadBodyStaysOutOfNodeRecords(t *testing.T) {
	env := newTranscriptEnv(transcriptBody(6, func(i int) string { return fmt.Sprintf("turn %d %s", i, transcriptCanary) }))
	h := env.handler()
	job := transcriptJob(nil)
	job.RayID = "ray-1"
	source := NewMockJobSource("transcript", nil)
	var logs []string
	var records []usage.UsageRecord
	var mu sync.Mutex
	runner := NewRunner(source, []JobHandler{h}, RunnerConfig{
		NodeID: "42", Verbose: true,
		ActivityFn:  func(level, msg string) { mu.Lock(); logs = append(logs, level+" "+msg); mu.Unlock() },
		JobRecordFn: func(r usage.UsageRecord) { mu.Lock(); records = append(records, r); mu.Unlock() },
	})
	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(*Job) StreamWriter { return stream })
	proceed, writer, start := runner.claimJob(context.Background(), job)
	if !proceed {
		t.Fatal("claim refused")
	}
	runner.executeJob(context.Background(), job, writer, start, false, 0)

	delivered, _ := json.Marshal(stream.endResult)
	if !stream.ended || !strings.Contains(string(delivered), transcriptCanary) {
		t.Fatalf("the result did not carry the conversation: ended=%v", stream.ended)
	}
	if len(source.AckedJobs()) != 1 {
		t.Fatal("job not acknowledged")
	}
	retained := []string{strings.Join(logs, "\n"), strings.Join(env.audit, "\n"), fmt.Sprintf("%+v %#v %v", job, job, job)}
	encodedJob, _ := json.Marshal(job)
	retained = append(retained, string(encodedJob))
	for _, record := range records {
		encoded, _ := json.Marshal(record)
		retained = append(retained, string(encoded), fmt.Sprintf("%+v", record))
	}
	for _, text := range retained {
		if strings.Contains(text, transcriptCanary) {
			t.Fatalf("conversation text reached a node record: %.200s", text)
		}
	}
	if len(env.audit) != 1 || !regexp.MustCompile(`^session transcript read job=job-1 lane=lane-a bytes=[0-9]+ status=ok$`).MatchString(env.audit[0]) {
		t.Fatalf("audit lines %q", env.audit)
	}
	if len(records) != 1 {
		t.Fatalf("usage records %d", len(records))
	}
}

func TestSessionTranscriptReadRefusalEndsTheJobWithoutRetry(t *testing.T) {
	env := newTranscriptEnv(nil)
	env.resolveE = ErrSessionUnbound
	source := NewMockJobSource("transcript", nil)
	runner := NewRunner(source, []JobHandler{env.handler()}, RunnerConfig{NodeID: "42", ActivityFn: func(string, string) {}})
	stream := &MockStreamWriter{}
	job := transcriptJob(nil)
	runner.executeJob(context.Background(), job, stream, time.Now(), false, 0)
	if len(source.FailedJobs()) != 1 || len(source.NackedJobs()) != 0 || !stream.errored || stream.ended {
		t.Fatalf("failed=%d nacked=%d errored=%v ended=%v", len(source.FailedJobs()), len(source.NackedJobs()), stream.errored, stream.ended)
	}
	if !strings.Contains(stream.erroredErr.Error(), "session_not_bound") {
		t.Fatalf("typed reason missing: %v", stream.erroredErr)
	}
}

func TestSessionTranscriptReadRetainedCopiesDropCursorAndPasscode(t *testing.T) {
	const cursor = "t1.123456.l.deadbeef"
	payload := map[string]any{"lane": "lane-a", "cursor": cursor, "direction": "older", "passcode": lanePasscode}
	raw, _ := json.Marshal(payload)
	for _, job := range []any{
		&Job{Type: JobTypeSessionTranscriptRead, Payload: payload, RawPayload: raw},
		&redisclient.Job{Type: JobTypeSessionTranscriptRead, Payload: payload, RawPayload: raw, RawData: map[string]any{"payload": string(raw)}},
		&redisapi.Job{Type: JobTypeSessionTranscriptRead, Payload: payload, RawPayload: raw, RawData: map[string]any{"payload": string(raw)}},
	} {
		encoded, err := json.Marshal(job)
		if err != nil {
			t.Fatal(err)
		}
		texts := []string{string(encoded)}
		for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
			texts = append(texts, fmt.Sprintf(format, job))
		}
		for _, text := range texts {
			if strings.Contains(text, cursor) || strings.Contains(text, lanePasscode) {
				t.Fatalf("retained rendering of %T keeps the cursor or passcode: %.160s", job, text)
			}
			if !strings.Contains(text, "lane-a") {
				t.Fatalf("retained rendering of %T lost the lane: %.160s", job, text)
			}
		}
	}
	if payload["cursor"] != cursor {
		t.Fatal("retention mutated the executing payload")
	}
	if !strings.Contains(jobprivacy.Text(JobTypeSessionTranscriptRead, payload, "bad "+cursor), "[REDACTED]") {
		t.Fatal("reflected cursor not redacted")
	}
}

func TestSessionTranscriptReadIsNotRetainedByTheNode(t *testing.T) {
	if retainsTerminalResult(JobTypeSessionTranscriptRead) {
		t.Fatal("the terminal event of a transcript read would be stored")
	}
}

// The resolver is told which harness process the job is bound to.
func TestSessionTranscriptReadResolvesForTheBoundHarnessProcess(t *testing.T) {
	env := newTranscriptEnv(transcriptBody(2, func(int) string { return "x" }))
	if _, reason := execTranscript(t, env.handler(), transcriptJob(nil)); reason != "" {
		t.Fatal(reason)
	}
	if len(env.resolvedFor) != 1 || env.resolvedFor[0] != "1235" {
		t.Fatalf("resolver asked for %v", env.resolvedFor)
	}
}

// countingSrc serves a large synthetic file and counts the bytes handed out.
type countingSrc struct {
	line []byte
	n    int
	read int64
}

func (c *countingSrc) Size() (int64, error) { return int64(len(c.line) * c.n), nil }
func (c *countingSrc) ReadAt(p []byte, off int64) (int, error) {
	size := int64(len(c.line) * c.n)
	if off >= size {
		return 0, io.EOF
	}
	n := len(p)
	if off+int64(n) > size {
		n = int(size - off)
	}
	for i := 0; i < n; i++ {
		c.read++
		p[i] = c.line[(off+int64(i))%int64(len(c.line))]
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// A hostile file cannot make one remote read touch more than the job budget
// plus the summary window, however large the lines are.
func TestSessionTranscriptReadHostileFileCostIsBounded(t *testing.T) {
	huge := transcriptLine(1, "assistant", strings.Repeat("a", 3<<20), "2.1.332")
	src := &countingSrc{line: []byte(huge), n: 40} // about 120 MiB
	env := newTranscriptEnv(nil)
	cfg := env.handler().cfg
	cfg.Open = func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		r, err := sessiontranscript.NewReader(harness, id, src)
		return r, func() error { return nil }, err
	}
	started := time.Now()
	out, reason := execTranscript(t, NewSessionTranscriptReadHandler(cfg), transcriptJob(nil))
	if reason != "" {
		t.Fatal(reason)
	}
	// 4 MiB summary window plus the job budget, with slack for chunk rounding.
	if limit := int64(JobReadBudget + 4<<20 + 1<<20); src.read > limit {
		t.Fatalf("one job read %d bytes, limit %d", src.read, limit)
	}
	if len(turnsOf(out)) == 0 || out["truncated"] != true {
		t.Fatalf("an oversized turn is not returned cut and flagged: %v", out["truncated"])
	}
	if size := marshaledSize(t, out); size > sessiontranscript.MaxPageBytes {
		t.Fatalf("result %d bytes", size)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatal("hostile read took too long")
	}
}

// A file with no turns in it makes the read budget, not the page, the thing
// that ends the read. Lines the adapter ignores cost bytes and return nothing.
func TestSessionTranscriptReadBudgetEndsAFileOfIgnoredLines(t *testing.T) {
	ignored := `{"type":"system","uuid":"x","padding":"` + strings.Repeat("a", 1000) + `"}` + "\n"
	src := &countingSrc{line: []byte(ignored), n: 40 << 10} // about 40 MiB
	env := newTranscriptEnv(nil)
	cfg := env.handler().cfg
	cfg.Open = func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		r, err := sessiontranscript.NewReader(harness, id, src)
		return r, func() error { return nil }, err
	}
	h := NewSessionTranscriptReadHandler(cfg)
	out, reason := execTranscript(t, h, transcriptJob(nil))
	if reason != "" {
		t.Fatal(reason)
	}
	if limit := int64(JobReadBudget + 4<<20 + 1<<20); src.read > limit || src.read < JobReadBudget {
		t.Fatalf("one job read %d bytes; the job budget is %d (limit with the summary window %d)", src.read, JobReadBudget, limit)
	}
	if out["bounded"] != true || len(turnsOf(out)) != 0 || out["next_cursor"] == "" {
		t.Fatalf("a budget stop is not flagged bounded with a cursor to continue: bounded=%v cursor=%v", out["bounded"], out["next_cursor"])
	}
}

// worstFirstPage is a first page filled to its caps with turns that escape to
// six bytes a character, and a newest turn whose digest does the same.
func worstFirstPage(unit int) []byte {
	var b strings.Builder
	for i := 0; i < 120; i++ {
		text := strings.Repeat("<", unit)
		if i == 119 {
			text = strings.Repeat("<", 400)
		}
		b.WriteString(transcriptLine(i, "assistant", text, "2.1.332"))
	}
	return []byte(b.String())
}

// The first page gives up room for its index. Whatever size the turns are, the
// whole result stays inside 64 KiB, so a first page always fits.
func TestSessionTranscriptReadFirstPageWithWorstCaseIndexFits(t *testing.T) {
	sawIndex := 0
	for unit := 100; unit <= 300; unit += 3 {
		env := newTranscriptEnv(worstFirstPage(unit))
		out, reason := execTranscript(t, env.handler(), transcriptJob(nil))
		if reason != "" {
			t.Fatalf("unit %d: %s", unit, reason)
		}
		index, ok := out["index"].(map[string]any)
		if !ok || len(index["digest"].(string)) < 200 {
			t.Fatalf("unit %d: no worst-case index: %v", unit, out["index"])
		}
		sawIndex++
		if size := marshaledSize(t, out); size > sessiontranscript.MaxPageBytes {
			t.Fatalf("unit %d: first page is %d bytes with its index, over the 64 KiB result", unit, size)
		}
	}
	if sawIndex == 0 {
		t.Fatal("nothing ran")
	}
}

// The final size check is a refusal, never a truncation.
func TestSessionTranscriptReadRefusesAResultOverTheCap(t *testing.T) {
	old := transcriptResultCap
	transcriptResultCap = 512
	defer func() { transcriptResultCap = old }()
	env := newTranscriptEnv(transcriptBody(5, func(i int) string { return strings.Repeat("a", 400) }))
	out, reason := execTranscript(t, env.handler(), transcriptJob(nil))
	if out != nil || reason != "result_too_large" {
		t.Fatalf("out=%v reason=%q", out != nil, reason)
	}
}
