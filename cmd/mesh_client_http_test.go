package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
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
	if err := os.WriteFile(p, []byte("client_http: [{port: 8080, uids: [1], target: a}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	if plans, reason := planMeshChatHTTP(dir, true); len(plans) != 0 || reason == "" {
		t.Errorf("a writable file must not enable a lane: %v %q", plans, reason)
	}
	if err := os.WriteFile(p, []byte("client_http: [{port: 8080, uids: [], target: a}]\n"), 0o600); err != nil {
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

func TestMeshChatHTTPDoctorLines(t *testing.T) {
	plans := []meshChatHTTPPlan{
		{Port: 18080, UIDs: []uint32{2001, 2002}, Target: "gpu-a", Model: "m"},
		{Port: 18081, UIDs: []uint32{2003}, Target: "gpu-b"},
	}
	lines, warn := meshChatHTTPDoctor(plans, "", func(p int) bool { return p == 18080 })
	if warn || len(lines) != 2 {
		t.Fatalf("%v %v", lines, warn)
	}
	for _, want := range []string{"127.0.0.1:18080", "gpu-a", "model m", "2001, 2002", "listening"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("missing %q in %q", want, lines[0])
		}
	}
	if !strings.Contains(lines[1], "any model") || !strings.Contains(lines[1], "not listening yet") {
		t.Errorf("second lane: %q", lines[1])
	}
	off, offWarn := meshChatHTTPDoctor(nil, "only on Linux", nil)
	if !offWarn || !strings.Contains(off[0], "disabled: only on Linux") {
		t.Errorf("unsupported: %v %v", off, offWarn)
	}
	var buf bytes.Buffer
	renderMeshChatDoctor(&buf, &meshChatDoctorStatus{Serving: "s", Client: "c", HTTP: off, HTTPWarn: offWarn})
	if !strings.Contains(buf.String(), "[WARN] client HTTP: disabled: only on Linux") {
		t.Errorf("lane lines missing from the section:\n%s", buf.String())
	}
}
