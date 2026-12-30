//go:build !windows

package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/stream/rules"
)

// Synthetic identities and documentation-range addresses only.
const (
	testOrg  = "00000000-0000-4000-8000-000000000001"
	testNode = "1297"
)

// fixtureSourceID is the id of the fixture definition's file source.
const fixtureSourceID = "auth"

var testIdentity = Identity{OrganizationID: testOrg, NodeID: testNode}

// testRules: one escalating alert per failed login (so every lossless line
// is individually visible in the outbox), plus the chained R5 correlation.
var testRules = map[string]string{
	"each_failure": "title: Synthetic each failure\ndetection:\n  selection:\n    event.outcome: failure\n  condition: selection\nx-aceteam:\n  group_by: [source.ip]\n",
	"failed":       "title: Synthetic failed\ndetection:\n  selection:\n    event.outcome: failure\n  condition: selection\nx-aceteam:\n  escalate: false\n  group_by: [source.ip]\n",
	"success":      "title: Synthetic success\ndetection:\n  selection:\n    event.outcome: success\n  condition: selection\nx-aceteam:\n  escalate: false\n  group_by: [source.ip]\n",
	"failures":     "title: Synthetic failures\ncorrelation:\n  type: event_count\n  rules: [failed]\n  group-by: [source.ip]\n  timespan: 10m\n  condition:\n    gte: 3\nx-aceteam:\n  escalate: false\n",
	"r5":           "title: Synthetic failures then success\ncorrelation:\n  type: temporal_ordered\n  rules: [failures, success]\n  group-by: [source.ip]\n  timespan: 10m\n",
}

type fixture struct {
	dir      string
	logDir   string
	logPath  string
	settings *config.StreamSettings
	pack     string
}

// writePack writes the synthetic pack under <dir>/packs/<digest> and returns
// its digest.
func writePack(t testing.TB, dir string, ruleSet map[string]string) string {
	t.Helper()
	tmp := t.TempDir()
	var manifest strings.Builder
	manifest.WriteString("id: synthetic-auth\nversion: 1.0.0\nparser: openssh\nrules:\n")
	for id, body := range ruleSet {
		fmt.Fprintf(&manifest, "  - id: %s\n    version: \"1\"\n    file: %s.yml\n", id, id)
		if err := os.WriteFile(filepath.Join(tmp, id+".yml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "pack.yml"), []byte(manifest.String()), 0600); err != nil {
		t.Fatal(err)
	}
	pack, err := rules.LoadPack(tmp)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, packsDir, strings.TrimPrefix(pack.Digest, "sha256:"))
	if err := os.MkdirAll(dst, 0700); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(tmp)
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(tmp, e.Name()))
		if err := os.WriteFile(filepath.Join(dst, e.Name()), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return pack.Digest
}

func fileSource(id, path string) map[string]any {
	return map[string]any{"id": id, "type": "file", "parser": "openssh", "path": path, "bind": nil, "port": nil}
}

func syslogSourceDef(id, kind string, port int) map[string]any {
	return map[string]any{"id": id, "type": kind, "parser": "openssh", "path": nil, "bind": "127.0.0.1", "port": port}
}

func writeDefinition(t testing.TB, dir, streamID, packDigest string, sources []map[string]any, evidence map[string]any) {
	t.Helper()
	if evidence == nil {
		evidence = map[string]any{"mode": "digest", "max_lines": 0, "max_bytes_per_line": 0}
	}
	def := map[string]any{
		"stream_id": streamID, "version": 1, "node_id": testNode, "sources": sources,
		"pack":     map[string]any{"id": "synthetic-auth", "version": "1.0.0", "digest": packDigest},
		"escalate": map[string]any{"flow_id": "00000000-0000-4000-8000-000000000002", "flow_version_id": "00000000-0000-4000-8000-000000000003", "input_map": map[string]any{"logs": "$logs"}, "max_per_hour": 60, "max_concurrent": 2, "max_run_cost_micro_usd": 1000000, "daily_cap_micro_usd": 5000000},
		"evidence": evidence, "time": "ingest", "synthetic": true,
	}
	data, err := json.Marshal(map[string]any{"organization_id": testOrg, "definition": def})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, definitionsDir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, definitionsDir, streamID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// newFixture lays out a stream dir with one file source on an allowlisted
// synthetic log. The log does not exist yet, so every line is new data.
func newFixture(t testing.TB, evidence map[string]any) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), logDir: t.TempDir()}
	f.logPath = filepath.Join(f.logDir, "auth.log")
	f.settings = &config.StreamSettings{AllowedPaths: []string{f.logDir + "/"}}
	f.pack = writePack(t, f.dir, testRules)
	writeDefinition(t, f.dir, "synthetic-auth", f.pack, []map[string]any{fileSource(fixtureSourceID, f.logPath)}, evidence)
	return f
}

func (f *fixture) config(allowed func() bool) Config {
	if allowed == nil {
		allowed = func() bool { return true }
	}
	return Config{Dir: f.dir, Identity: testIdentity, Settings: f.settings, Allowed: allowed, CheckInterval: 50 * time.Millisecond}
}

// start runs the host until the returned stop is called.
func (f *fixture) start(t testing.TB, cfg Config) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	waitFor(t, 5*time.Second, "status socket", func() bool {
		s, err := RequestStatus(f.dir)
		return err == nil && (len(s.Streams) > 0 || len(s.Refused) > 0) && (len(s.Streams) == 0 || s.Streams[0].State == StateRunning)
	})
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("stream host did not stop")
			return nil
		}
	}
}

// waitForCeilingScale stretches every waitFor ceiling. A ceiling is only a
// failure guard: waitFor returns as soon as ok() holds, so a larger one costs
// nothing when the test passes. These tests start real child processes and
// file tailers, and a loaded CI runner missed the original 5-20 s ceilings
// (#2469). No caller uses waitFor to assert that something does not happen.
// resolveWaitForCeilingScale decides the value; it is read once per run.
var waitForCeilingScale = resolveWaitForCeilingScale(os.Getenv)

const (
	// waitForCeilingScaleEnv overrides the scale with a whole number from 1
	// to maxWaitForCeilingScale.
	waitForCeilingScaleEnv   = "CITADEL_TEST_WAIT_SCALE"
	ciWaitForCeilingScale    = 4
	localWaitForCeilingScale = 1
	maxWaitForCeilingScale   = 20
)

// resolveWaitForCeilingScale keeps local runs on the tight ceilings and
// stretches them only where CI is set, unless waitForCeilingScaleEnv names a
// scale. A malformed or out-of-range override is ignored rather than trusted,
// so a typo can neither zero every ceiling nor push a failing run past the
// package test timeout.
func resolveWaitForCeilingScale(getenv func(string) string) time.Duration {
	if v := strings.TrimSpace(getenv(waitForCeilingScaleEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= maxWaitForCeilingScale {
			return time.Duration(n)
		}
	}
	if getenv("CI") != "" {
		return ciWaitForCeilingScale
	}
	return localWaitForCeilingScale
}

func waitFor(t testing.TB, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit * waitForCeilingScale)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitTailerAtEOF waits until the file source has published a cursor at the
// current end of the log. A runner reports StateRunning before its tailer has
// opened the file, and a tailer with no checkpoint starts at EOF, so a line
// appended before this cursor appears can be skipped as GapStartedAtEOF
// (#2469). Waiting on the cursor, not on the clock, is what makes the next
// append new data. The file must exist with no lines appended since start.
func waitTailerAtEOF(t testing.TB, dir, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	ino, ok := fileInode(info)
	if !ok {
		t.Fatal("log inode unavailable")
	}
	waitFor(t, 10*time.Second, "tailer cursor at end of log", func() bool {
		s, err := RequestStatus(dir)
		if err != nil || len(s.Streams) != 1 || len(s.Streams[0].Sources) == 0 {
			return false
		}
		r := s.Streams[0].Sources[0].Resume
		return r != nil && r.Path == path && r.Inode == ino && r.Offset == info.Size()
	})
}

func appendLines(t testing.TB, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

func failLine(ip string, n int) string {
	return fmt.Sprintf("sshd[%d]: Failed password for user%d from %s port %d ssh2", 1000+n%1000, n, ip, 1024+n%60000)
}

func successLine(ip string, n int) string {
	return fmt.Sprintf("sshd[%d]: Accepted password for user%d from %s port %d ssh2", 1000+n%1000, n, ip, 1024+n%60000)
}

// burst returns groups of four failures then one success, one source address
// per group: 4*groups each_failure alerts and groups R5 alerts.
func burst(groups int) []string {
	var lines []string
	n := 0
	for g := 0; g < groups; g++ {
		ip := fmt.Sprintf("198.51.%d.%d", 100+g/250, 1+g%250)
		for i := 0; i < 4; i++ {
			lines = append(lines, failLine(ip, n))
			n++
		}
		lines = append(lines, successLine(ip, n))
		n++
	}
	return lines
}

func outbox(t testing.TB, dir, streamID string) []rules.Alert {
	t.Helper()
	store, err := OpenStore(filepath.Join(dir, storeFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rows, err := store.Outbox(streamID)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]rules.Alert, 0, len(rows))
	for _, row := range rows {
		var a rules.Alert
		if err := json.Unmarshal(row.Record, &a); err != nil {
			t.Fatal(err)
		}
		if a.AlertID != row.AlertID {
			t.Fatal("outbox row id differs from its record")
		}
		out = append(out, a)
	}
	return out
}

func countRule(alerts []rules.Alert, id string) int {
	n := 0
	for _, a := range alerts {
		if a.RuleID == id {
			n++
		}
	}
	return n
}

// checkExactlyOnce requires one each_failure alert per failed line, by its
// raw reference, and the expected number of R5 alerts.
func checkExactlyOnce(t testing.TB, alerts []rules.Alert, failures, r5 int) {
	t.Helper()
	seen := map[string]int{}
	for _, a := range alerts {
		if a.RuleID != "each_failure" {
			continue
		}
		if len(a.RawRefs) != 1 {
			t.Fatalf("alert without exactly one raw reference: %+v", a)
		}
		seen[a.RawRefs[0]]++
	}
	for ref, n := range seen {
		if n != 1 {
			t.Fatalf("line %s alerted %d times", ref, n)
		}
	}
	if len(seen) != failures {
		t.Fatalf("got %d distinct failure alerts, want %d", len(seen), failures)
	}
	if got := countRule(alerts, "r5"); got != r5 {
		t.Fatalf("got %d R5 alerts, want %d", got, r5)
	}
}
