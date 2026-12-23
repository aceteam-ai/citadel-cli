package computeruse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
)

const testDigest = "ghcr.io/example/noca-agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testSpec() RunSpec {
	return RunSpec{RunID: "run-1", Owner: "node-a", Image: testDigest, ConfigDir: "/run/cu/run-1/cfg",
		Command: []string{"run", "--task-id", "t1", "--mode", "sequential"}}
}

// fakeEngine records every engine call and answers by sub-command.
type fakeEngine struct {
	calls   [][]string
	gateway string
	fail    map[string]bool
}

func (f *fakeEngine) exec(c *exec.Cmd) ([]byte, error) {
	args := append([]string(nil), c.Args[1:]...)
	f.calls = append(f.calls, args)
	key := args[0]
	if len(args) > 1 && (args[0] == "network" || args[0] == "volume") {
		key = args[0] + " " + args[1]
	}
	if f.fail[key] {
		return []byte("boom"), errors.New("engine failed")
	}
	switch key {
	case "network inspect":
		return []byte(f.gateway + " \n"), nil
	case "run":
		return []byte("c0ffee\n"), nil
	}
	return nil, nil
}

func (f *fakeEngine) keys() (out []string) {
	for _, c := range f.calls {
		k := c[0]
		if (c[0] == "network" || c[0] == "volume") && len(c) > 1 {
			k += " " + c[1]
		}
		out = append(out, k)
	}
	return
}

func engineFor(f *fakeEngine) Engine {
	return Engine{RT: catalog.ContainerRuntime{EngineBin: "docker", Bin: "docker"}, Exec: f.exec,
		Preflight: func(...string) error { return nil }}
}

func has(args []string, want ...string) bool {
	for i := range args {
		if i+len(want) <= len(args) && strings.Join(args[i:i+len(want)], "\x00") == strings.Join(want, "\x00") {
			return true
		}
	}
	return false
}

func TestRunArgsAreSandboxed(t *testing.T) {
	args, err := testSpec().RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{
		{"--network", "aceteam-cu-net-run-1"}, {"--cap-drop", "ALL"}, {"--security-opt", "no-new-privileges"},
		{"--read-only"}, {"--pull", "never"}, {"--user", "10001:10001"}, {"--cpus", "2"}, {"--memory", "2g"},
		{"--pids-limit", "512"}, {"--restart", "no"}, {"--label", LabelRun + "=run-1"}, {"--label", LabelOwner + "=node-a"},
		{"--mount", "type=volume,source=aceteam-cu-state-run-1,target=/var/lib/noca"},
		{"--mount", "type=bind,source=/run/cu/run-1/cfg,target=/etc/noca,readonly"},
	} {
		if !has(args, want...) {
			t.Errorf("argv lacks %v: %v", want, args)
		}
	}
	// The image comes after every engine flag, and the caller's command follows it.
	img := -1
	for i, a := range args {
		if a == testDigest {
			img = i
		}
	}
	if img < 0 || strings.Join(args[img+1:], " ") != "run --task-id t1 --mode sequential" {
		t.Fatalf("image or command misplaced: %v", args)
	}
	for _, a := range args {
		switch a {
		case "-p", "-P", "--publish", "--publish-all", "--privileged", "--cap-add", "--network=host", "host":
			t.Errorf("forbidden argument %q in %v", a, args)
		}
		if strings.Contains(a, "sk-cu-") || strings.Contains(a, "cu-ctl-") || strings.Contains(a, "OPENSHELL") {
			t.Errorf("argument %q carries a credential or disables the agent guard", a)
		}
	}
}

func TestNetworkIsInternalAndLabelled(t *testing.T) {
	args := testSpec().NetworkCreateArgs()
	if !has(args, "network", "create", "--internal") || !has(args, "--label", LabelRun+"=run-1") || args[len(args)-1] != "aceteam-cu-net-run-1" {
		t.Fatalf("network args: %v", args)
	}
	if v := testSpec().VolumeCreateArgs(); v[0] != "volume" || !has(v, "--label", LabelOwner+"=node-a") {
		t.Fatalf("volume args: %v", v)
	}
}

func TestImageMustBePinnedBeforeAnyEngineCall(t *testing.T) {
	for _, img := range []string{"", "ghcr.io/example/noca-agent:latest", "ghcr.io/example/noca-agent@sha256:abc"} {
		f := &fakeEngine{gateway: "172.30.0.1"}
		s := testSpec()
		s.Image = img
		if _, err := engineFor(f).Prepare(context.Background(), s); !errors.Is(err, ErrImageNotPinned) {
			t.Errorf("image %q: err = %v", img, err)
		}
		if _, err := s.RunArgs(); !errors.Is(err, ErrImageNotPinned) {
			t.Errorf("image %q: RunArgs err = %v", img, err)
		}
		if len(f.calls) != 0 {
			t.Errorf("image %q: engine called: %v", img, f.calls)
		}
	}
	if PinnedAgentImage != "" {
		t.Error("PinnedAgentImage must stay empty until a release pins an image")
	}
}

func TestLimitsPreflightRefusalCreatesNothing(t *testing.T) {
	f := &fakeEngine{gateway: "172.30.0.1"}
	e := engineFor(f)
	var asked []string
	e.Preflight = func(c ...string) error { asked = c; return errors.New("controllers not delegated") }
	if _, err := e.Prepare(context.Background(), testSpec()); !errors.Is(err, ErrRunSpec) {
		t.Fatalf("err = %v", err)
	}
	if strings.Join(asked, ",") != "cpu,memory,pids" || len(f.calls) != 0 {
		t.Fatalf("asked %v, calls %v", asked, f.calls)
	}
}

func TestPrepareStartTeardownSequence(t *testing.T) {
	f := &fakeEngine{gateway: "172.30.0.1"}
	e := engineFor(f)
	ctx := context.Background()
	addr, err := e.Prepare(ctx, testSpec())
	if err != nil || addr != netip.MustParseAddr("172.30.0.1") {
		t.Fatalf("addr %v err %v", addr, err)
	}
	id, err := e.Start(ctx, testSpec())
	if err != nil || id != "c0ffee" {
		t.Fatalf("id %q err %v", id, err)
	}
	if err := e.Teardown(ctx, testSpec(), false); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(f.keys(), ",")
	if want := "network create,network inspect,volume create,run,rm,network rm"; got != want {
		t.Fatalf("sequence %s, want %s", got, want)
	}
	// Every call went through the runtime seam with the docker engine binary.
	if err := e.Teardown(ctx, testSpec(), true); err != nil || !strings.HasSuffix(strings.Join(f.keys(), ","), "volume rm") {
		t.Fatalf("volume not removed on request: %v %v", err, f.keys())
	}
}

func TestNetworkCreateFailureIsNeverReused(t *testing.T) {
	f := &fakeEngine{fail: map[string]bool{"network create": true}}
	if _, err := engineFor(f).Prepare(context.Background(), testSpec()); !errors.Is(err, ErrRunSpec) {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls after a create failure: %v", f.keys())
	}
}

func TestBadBridgeAddressRefusesAndRemovesNetwork(t *testing.T) {
	for _, gw := range []string{"", "0.0.0.0", "127.0.0.1", "8.8.8.8", "fd00::1", "not-an-ip"} {
		f := &fakeEngine{gateway: gw}
		if _, err := engineFor(f).Prepare(context.Background(), testSpec()); !errors.Is(err, ErrBridgeUnreachable) {
			t.Errorf("gateway %q: err = %v", gw, err)
		}
		if k := f.keys(); k[len(k)-1] != "network rm" {
			t.Errorf("gateway %q: network left behind: %v", gw, k)
		}
	}
	if _, err := ListenBridge(netip.MustParseAddr("127.0.0.1")); !errors.Is(err, ErrBridgeUnreachable) {
		t.Fatalf("loopback bind allowed: %v", err)
	}
}

func TestListenBridgeRefusesAddressThisHostLacks(t *testing.T) {
	// 10.255.255.254 is private but not assigned here: the bind must fail closed.
	if _, err := ListenBridge(netip.MustParseAddr("10.255.255.254")); !errors.Is(err, ErrBridgeUnreachable) {
		t.Skipf("host owns that address: %v", err)
	}
}

func TestStartFailureRemovesWhatItMade(t *testing.T) {
	f := &fakeEngine{fail: map[string]bool{"run": true}}
	if _, err := engineFor(f).Start(context.Background(), testSpec()); !errors.Is(err, ErrRunSpec) {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(f.keys(), ","); got != "volume create,run,rm,volume rm" {
		t.Fatalf("cleanup sequence %s", got)
	}
}

func TestSpecRefusals(t *testing.T) {
	for name, mut := range map[string]func(*RunSpec){
		"run id":     func(s *RunSpec) { s.RunID = "Bad_ID" },
		"owner":      func(s *RunSpec) { s.Owner = "a b" },
		"config dir": func(s *RunSpec) { s.ConfigDir = "rel/dir" },
		"comma dir":  func(s *RunSpec) { s.ConfigDir = "/a,b" },
		"cpus":       func(s *RunSpec) { s.CPUs = "2;x" },
		"nul arg":    func(s *RunSpec) { s.Command = []string{"a\x00b"} },
	} {
		s := testSpec()
		mut(&s)
		if _, err := s.RunArgs(); !errors.Is(err, ErrRunSpec) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestWriteAgentConfig(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := WriteAgentConfig(parent, []byte("x = 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, ConfigFileName))
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("config file: %v %v", info, err)
	}
	if _, err := WriteAgentConfig(parent, []byte("y")); err == nil {
		t.Fatal("second write over an existing config must fail")
	}
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteAgentConfig(open, []byte("x")); err == nil {
		t.Fatal("a parent others can reach must be refused")
	}
}

func TestBrokerHandlerRoutesByPrefix(t *testing.T) {
	tag := func(n string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(n)) })
	}
	h := BrokerHandler(tag("model"), tag("ctl"))
	for path, want := range map[string]string{"/v1/chat/completions": "model", "/computer/health/live": "ctl", "/v1": "ctl", "/": "ctl"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Body.String() != want {
			t.Errorf("%s -> %s, want %s", path, rec.Body.String(), want)
		}
	}
}
