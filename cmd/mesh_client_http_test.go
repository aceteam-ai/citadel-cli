package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/meshclient"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestPlanMeshChatHTTPIsDenyByDefaultAndFollowsConfig(t *testing.T) {
	dir := trustedCfgDir(t)
	if plans, reason := planMeshChatHTTP(dir, true); len(plans) != 0 || reason != "" {
		t.Errorf("no config must mean no lanes and no complaint: %v %q", plans, reason)
	}
	if err := config.SaveMeshChat(dir, &config.MeshChat{ClientHTTP: []config.MeshChatHTTP{{Port: 18080, UIDs: []uint32{1001}, Target: "gpu-a", Model: "m"}}}); err != nil {
		t.Fatal(err)
	}
	plans, reason := planMeshChatHTTP(dir, true)
	if reason != "" || len(plans) != 1 || plans[0].Port != 18080 || plans[0].Target != "gpu-a" || plans[0].Model != "m" || plans[0].UIDs[0] != 1001 {
		t.Errorf("plan wrong: %+v %q", plans, reason)
	}
	if plans, reason := planMeshChatHTTP(dir, false); len(plans) != 0 || !strings.Contains(reason, "Linux") {
		t.Errorf("an unsupported OS must refuse with a reason: %v %q", plans, reason)
	}
}

func TestPlanMeshChatHTTPRefusesAFileOthersCanEditOrThatIsInvalid(t *testing.T) {
	dir := trustedCfgDir(t)
	p := dir + "/mesh-chat.yaml"
	if err := os.WriteFile(p, []byte("client_http: [{port: 18080, uids: [1], target: a}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	if plans, reason := planMeshChatHTTP(dir, true); len(plans) != 0 || reason == "" {
		t.Errorf("a writable file must not enable a lane: %v %q", plans, reason)
	}
	if err := os.WriteFile(p, []byte("client_http: [{port: 18080, uids: [], target: a}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if plans, reason := planMeshChatHTTP(dir, true); len(plans) != 0 || reason == "" {
		t.Errorf("an invalid lane must not be partially enabled: %v %q", plans, reason)
	}
}

func TestStartMeshChatClientHTTPDoesNothingWithoutLanes(t *testing.T) {
	if dones := startMeshChatClientHTTP(context.Background(), trustedCfgDir(t), http.NotFoundHandler(), nil, func(string, ...any) {}); dones != nil {
		t.Fatal("started a listener with no lane configured")
	}
}

// The worker wiring end to end against the real kernel socket table: the
// process's own uid is admitted on one lane and refused on another, a lane's
// target and model are fixed by config, and the listeners stop with the worker.
func TestStartMeshChatClientHTTPServesLanesAdmittedByUID(t *testing.T) {
	if _, err := (meshclient.ProcSocketTable{}).Snapshot(); err != nil || !meshclient.Supported {
		t.Skip("kernel socket table not available here")
	}
	own := uint32(os.Getuid())
	open, closed := freePort(t), freePort(t)
	dir := trustedCfgDir(t)
	if err := config.SaveMeshChat(dir, &config.MeshChat{ClientHTTP: []config.MeshChatHTTP{
		{Port: open, UIDs: []uint32{own}, Target: "lane-peer", Model: "lane-model"},
		{Port: closed, UIDs: []uint32{own + 1}, Target: "other-peer"},
	}}); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	var gotTarget atomic.Value
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotTarget.Store(r.Header.Get(meshclient.TargetHeader))
		_, _ = io.WriteString(w, "forwarded")
	})
	ctx, cancel := context.WithCancel(context.Background())
	dones := startMeshChatClientHTTP(ctx, dir, base, nil, func(string, ...any) {})
	if len(dones) != 2 {
		t.Fatalf("expected two listeners, got %d", len(dones))
	}

	waitListening := func(port int) {
		for i := 0; i < 150; i++ {
			if c, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
				_ = c.Close()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("port %d never started listening", port)
	}
	waitListening(open)
	waitListening(closed)
	post := func(port int, body string) (string, error) {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port), strings.NewReader(body))
		req.Header.Set(meshclient.TargetHeader, "attacker-chosen")
		resp, err := (&http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return fmt.Sprintf("%d %s", resp.StatusCode, b), nil
	}

	if out, err := post(open, `{"model":"lane-model"}`); err != nil || out != "200 forwarded" {
		t.Fatalf("admitted lane: %q %v", out, err)
	}
	if gotTarget.Load() != "lane-peer" {
		t.Errorf("forwarder saw target %v; the lane fixes lane-peer", gotTarget.Load())
	}
	if out, _ := post(open, `{"model":"another"}`); !strings.HasPrefix(out, "403") {
		t.Errorf("a different model on a pinned lane: %q", out)
	}
	before := hits.Load() // the two probe connects above never reach the handler
	if out, err := post(closed, `{}`); err == nil {
		t.Errorf("a lane that does not list this uid served a request: %q", out)
	}
	if hits.Load() != before {
		t.Error("handler ran for a uid not on the lane")
	}

	cancel()
	for _, d := range dones {
		select {
		case <-d:
		case <-time.After(3 * time.Second):
			t.Fatal("listener did not stop with the worker context")
		}
	}
}

func listenRow(port int, uid uint32) meshclient.SocketEntry {
	return meshclient.SocketEntry{Local: netip.MustParseAddrPort(fmt.Sprintf("127.0.0.1:%d", port)), State: 0x0a, UID: uid}
}

func TestMeshChatHTTPDoctorLines(t *testing.T) {
	plans := []meshChatHTTPPlan{
		{Port: 18080, UIDs: []uint32{2001, 2002}, Target: "gpu-a", Model: "m"},
		{Port: 18081, UIDs: []uint32{2003}, Target: "gpu-b"},
	}
	const own = 1000
	rows := func(port int) ([]meshclient.SocketEntry, error) {
		if port == 18080 {
			return []meshclient.SocketEntry{listenRow(port, own)}, nil
		}
		return nil, nil
	}
	lines := meshChatHTTPDoctor(plans, "", laneHolder(own), rows)
	if len(lines) != 2 || lines[0].Warn || lines[1].Warn {
		t.Fatalf("%+v", lines)
	}
	for _, want := range []string{"127.0.0.1:18080", "gpu-a", "model m", "2001, 2002", "listening (held by this node's user)"} {
		if !strings.Contains(lines[0].Text, want) {
			t.Errorf("missing %q in %q", want, lines[0].Text)
		}
	}
	if !strings.Contains(lines[1].Text, "any model") || !strings.Contains(lines[1].Text, "not listening yet") {
		t.Errorf("second lane: %q", lines[1].Text)
	}
	off := meshChatHTTPDoctor(nil, "only on Linux", laneHolder(own), rows)
	if len(off) != 1 || !off[0].Warn || !strings.Contains(off[0].Text, "disabled: only on Linux") {
		t.Errorf("unsupported: %+v", off)
	}
	var buf bytes.Buffer
	renderMeshChatDoctor(&buf, &meshChatDoctorStatus{Serving: "s", Client: "c", HTTP: off})
	if !strings.Contains(buf.String(), "[WARN] client HTTP: disabled: only on Linux") {
		t.Errorf("lane lines missing from the section:\n%s", buf.String())
	}
}

// A lane port taken by another user is the worst case: a bare dial would call it
// "listening". It must be a warning that names the holder.
func TestMeshChatHTTPDoctorWarnsWhenAnotherUserHoldsTheLanePort(t *testing.T) {
	plans := []meshChatHTTPPlan{{Port: 18080, UIDs: []uint32{2001}, Target: "gpu-a"}}
	const own = 1000
	for name, rows := range map[string][]meshclient.SocketEntry{
		"squatter instead of the node": {listenRow(18080, 4242)},
		"squatter beside the node":     {listenRow(18080, own), listenRow(18080, 4242)},
		"wildcard squatter":            {{Local: netip.MustParseAddrPort("0.0.0.0:18080"), State: 0x0a, UID: 4242}},
	} {
		lines := meshChatHTTPDoctor(plans, "", laneHolder(own), func(int) ([]meshclient.SocketEntry, error) { return rows, nil })
		if len(lines) != 1 || !lines[0].Warn || !strings.Contains(lines[0].Text, "4242") || !strings.Contains(lines[0].Text, "would reach that process") || strings.Contains(lines[0].Text, "listening (held") {
			t.Errorf("%s: %+v", name, lines)
		}
	}
	// A table that cannot be read is also a warning, never a quiet "listening".
	lines := meshChatHTTPDoctor(plans, "", laneHolder(own), func(int) ([]meshclient.SocketEntry, error) { return nil, errors.New("no table") })
	if len(lines) != 1 || !lines[0].Warn || !strings.Contains(lines[0].Text, "cannot tell who holds the port") {
		t.Errorf("unreadable table: %+v", lines)
	}
	var buf bytes.Buffer
	renderMeshChatDoctor(&buf, &meshChatDoctorStatus{HTTP: meshChatHTTPDoctor(plans, "", laneHolder(own), func(int) ([]meshclient.SocketEntry, error) {
		return []meshclient.SocketEntry{listenRow(18080, 4242)}, nil
	})})
	if !strings.Contains(buf.String(), "[WARN] client HTTP:") {
		t.Errorf("not rendered as a warning:\n%s", buf.String())
	}
}

func TestStartMeshChatClientHTTPLogsARefusalNamingTheHolderWhenThePortIsTaken(t *testing.T) {
	if !meshclient.Supported {
		t.Skip("Linux only")
	}
	squatter, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer squatter.Close()
	port := squatter.Addr().(*net.TCPAddr).Port
	dir := trustedCfgDir(t)
	if err := config.SaveMeshChat(dir, &config.MeshChat{ClientHTTP: []config.MeshChatHTTP{{Port: port, UIDs: []uint32{1}, Target: "gpu-a"}}}); err != nil {
		t.Fatal(err)
	}
	table := fakeListenerTable{entries: []meshclient.SocketEntry{{Local: netip.MustParseAddrPort(squatter.Addr().String()), State: 0x0a, UID: 4242}}}
	var mu sync.Mutex
	var logs []string
	dones := startMeshChatClientHTTP(context.Background(), dir, http.NotFoundHandler(), table, func(f string, a ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(f, a...))
		mu.Unlock()
	})
	if len(dones) != 1 {
		t.Fatalf("%d listeners", len(dones))
	}
	select {
	case err := <-dones[0]:
		var held *meshclient.PortHeldError
		if !errors.As(err, &held) {
			t.Fatalf("got %v, want a PortHeldError", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a taken port did not stop the lane")
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "REFUSED") || !strings.Contains(joined, "4242") {
		t.Errorf("the refusal must be logged and name the holder:\n%s", joined)
	}
}

type fakeListenerTable struct{ entries []meshclient.SocketEntry }

func (f fakeListenerTable) Snapshot() ([]meshclient.SocketEntry, error) { return f.entries, nil }

func noLockFile(string) (uint32, error) { return 0, fs.ErrNotExist }

func laneHolder(uid uint32) meshChatLaneHolder {
	return meshChatLaneHolder{UID: uid, Source: "test"}
}

// A worker running as another user than whoever runs doctor (a system unit as
// root, doctor as a login user) owns its lane ports: the port held by the worker's
// user is healthy, and one held by the doctor user is the squatter.
func TestMeshChatLaneHolderIsTheRunningWorkersUser(t *testing.T) {
	const doctor, worker = 1000, 0
	held := func(string) (bool, int) { return true, 4321 }
	ownerOf := func(pid int) (uint32, bool) {
		if pid != 4321 {
			t.Errorf("looked up pid %d", pid)
		}
		return worker, true
	}
	holder := meshChatLaneHolderFor("/state", doctor, held, ownerOf, noLockFile)
	if holder.UID != worker || !strings.Contains(holder.Source, "worker") {
		t.Fatalf("holder = %+v, want the worker's user", holder)
	}
	plans := []meshChatHTTPPlan{{Port: 18080, UIDs: []uint32{2001}, Target: "gpu-a"}}
	rows := func(uid uint32) func(int) ([]meshclient.SocketEntry, error) {
		return func(int) ([]meshclient.SocketEntry, error) {
			return []meshclient.SocketEntry{listenRow(18080, uid)}, nil
		}
	}
	ok := meshChatHTTPDoctor(plans, "", holder, rows(worker))
	if len(ok) != 1 || ok[0].Warn || !strings.Contains(ok[0].Text, "listening (held by this node's user)") {
		t.Errorf("the worker's own listener was flagged: %+v", ok)
	}
	bad := meshChatHTTPDoctor(plans, "", holder, rows(doctor))
	if len(bad) != 1 || !bad[0].Warn || !strings.Contains(bad[0].Text, "1000") {
		t.Errorf("a listener owned by the doctor user, not the worker, must warn: %+v", bad)
	}
}

func TestMeshChatLaneHolderFallsBackToTheDoctorUser(t *testing.T) {
	for name, tc := range map[string]struct {
		held    func(string) (bool, int)
		ownerOf func(int) (uint32, bool)
	}{
		"no worker running":    {func(string) (bool, int) { return false, 0 }, func(int) (uint32, bool) { return 0, true }},
		"owner cannot be read": {func(string) (bool, int) { return true, 7 }, func(int) (uint32, bool) { return 0, false }},
		"worker pid not known": {func(string) (bool, int) { return true, 0 }, func(int) (uint32, bool) { return 0, true }},
	} {
		if h := meshChatLaneHolderFor("/state", 1000, tc.held, tc.ownerOf, noLockFile); h.UID != 1000 {
			t.Errorf("%s: holder %+v, want the doctor's uid", name, h)
		}
	}
}

// The limits in mesh-chat.yaml reach the socket and every lane.
func TestMeshChatLimitsFromConfigReachThePlans(t *testing.T) {
	dir := trustedCfgDir(t)
	if err := config.SaveMeshChat(dir, &config.MeshChat{
		ClientSocketUIDs: []uint32{1}, MaxInFlight: 3, BodyReadTimeoutSeconds: 7,
		ClientHTTP: []config.MeshChatHTTP{{Port: 18080, UIDs: []uint32{1}, Target: "gpu-a"}},
	}); err != nil {
		t.Fatal(err)
	}
	sock := planMeshChatSocket(dir, true)
	if sock.MaxInFlight != 3 || sock.BodyReadTimeout != 7*time.Second {
		t.Errorf("socket plan limits: %+v", sock)
	}
	lanes, reason := planMeshChatHTTP(dir, true)
	if reason != "" || len(lanes) != 1 || lanes[0].MaxInFlight != 3 || lanes[0].BodyReadTimeout != 7*time.Second {
		t.Errorf("lane plan limits: %+v %q", lanes, reason)
	}
}

// A client socket path clients could not connect to is reported as the reason the
// socket is off, in the plan the worker and doctor share.
func TestPlanMeshChatSocketRefusesATooLongPath(t *testing.T) {
	dir := trustedCfgDir(t)
	long := "/" + strings.Repeat("d", meshclient.MaxSocketPathBytes)
	if err := config.SaveMeshChat(dir, &config.MeshChat{ClientSocketUIDs: []uint32{1}, ClientSocketPath: long}); err != nil {
		t.Fatal(err)
	}
	plan := planMeshChatSocket(dir, true)
	if plan.Enabled || !strings.Contains(plan.Reason, "too long") {
		t.Fatalf("plan = %+v", plan)
	}
}

// A root-run worker whose owner-only state directory the doctor user cannot read:
// IsHeld cannot see the lock, so the worker's user is not found. The doctor user's
// own uid must not be assumed (it would flag the worker's own listener as a
// squatter); the lane is reported as unjudgeable instead. Where the lock file's
// owner can be read, that owner is used.
func TestMeshChatLaneHolderWithAnUnreadableWorkerLock(t *testing.T) {
	notHeld := func(string) (bool, int) { return false, 0 }
	noPID := func(int) (uint32, bool) { return 0, false }

	unreadable := func(string) (uint32, error) { return 0, fs.ErrPermission }
	h := meshChatLaneHolderFor("/state", 1000, notHeld, noPID, unreadable)
	if !h.Unknown {
		t.Fatalf("an unreadable lock must leave the holder unknown, got %+v", h)
	}
	plans := []meshChatHTTPPlan{{Port: 18080, UIDs: []uint32{2001}, Target: "gpu-a"}}
	rows := func(int) ([]meshclient.SocketEntry, error) { return []meshclient.SocketEntry{listenRow(18080, 0)}, nil }
	lines := meshChatHTTPDoctor(plans, "", h, rows)
	if len(lines) != 1 || !lines[0].Warn || strings.Contains(lines[0].Text, "would reach that process") || !strings.Contains(lines[0].Text, "cannot tell whether") {
		t.Errorf("an unjudgeable listener must say so, not claim a squatter: %+v", lines)
	}

	owned := func(string) (uint32, error) { return 0, nil }
	h = meshChatLaneHolderFor("/state", 1000, notHeld, noPID, owned)
	if h.Unknown || h.UID != 0 {
		t.Fatalf("a readable lock file's owner is the worker's user, got %+v", h)
	}
	if lines := meshChatHTTPDoctor(plans, "", h, rows); len(lines) != 1 || lines[0].Warn {
		t.Errorf("the worker's own (root) listener was flagged: %+v", lines)
	}
}
