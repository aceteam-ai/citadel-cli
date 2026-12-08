package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

// trustedDir is a temp dir only this user can write, whatever the umask
// (t.TempDir's subdirectory follows it).
func trustedDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestMeshChatDefaultIsDenyAll(t *testing.T) {
	c, err := LoadMeshChat(trustedDir(t))
	if err != nil || len(c.ClientSocketUIDs) != 0 || c.ClientSocketPath != "" {
		t.Fatalf("missing file must be the deny-all default: %+v %v", c, err)
	}
}

func TestMeshChatRoundTrip(t *testing.T) {
	dir := trustedDir(t)
	if err := SaveMeshChat(dir, &MeshChat{ClientSocketUIDs: []uint32{1001, 1002}, ClientSocketPath: "/run/x.sock"}); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if err != nil || len(c.ClientSocketUIDs) != 2 || c.ClientSocketUIDs[1] != 1002 || c.ClientSocketPath != "/run/x.sock" {
		t.Fatalf("round trip: %+v %v", c, err)
	}
}

func TestMeshChatMalformedFileIsDenyAllWithError(t *testing.T) {
	dir := trustedDir(t)
	if err := os.WriteFile(filepath.Join(dir, "mesh-chat.yaml"), []byte("client_socket_uids: [not-a-number"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if err == nil || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("malformed file must fail closed: %+v %v", c, err)
	}
}

func TestMeshChatWritableByOthersIsNotTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	dir := trustedDir(t)
	p := filepath.Join(dir, "mesh-chat.yaml")
	if err := os.WriteFile(p, []byte("client_socket_uids: [1234]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if !errors.Is(err, ErrMeshChatConfigUntrusted) || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("a world-writable allowlist must not be honoured: %+v %v", c, err)
	}
}

func TestMeshChatSymlinkIsNotTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlinks")
	}
	dir := trustedDir(t)
	real := filepath.Join(trustedDir(t), "elsewhere.yaml")
	if err := os.WriteFile(real, []byte("client_socket_uids: [1234]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "mesh-chat.yaml")); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadMeshChat(dir); err == nil || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("symlinked allowlist must be refused: %+v %v", c, err)
	}
}

func TestMeshChatDirectoryWritableByOthersIsNotTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	dir := trustedDir(t)
	if err := SaveMeshChat(dir, &MeshChat{ClientSocketUIDs: []uint32{1234}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if !errors.Is(err, ErrMeshChatConfigUntrusted) || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("an allowlist in a directory others can write must not be honoured: %+v %v", c, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadMeshChat(dir); err != nil || len(c.ClientSocketUIDs) != 1 {
		t.Fatalf("a 0755 directory is fine: %+v %v", c, err)
	}
}

func writeMeshChat(t *testing.T, body string) string {
	t.Helper()
	dir := trustedDir(t)
	if err := os.WriteFile(filepath.Join(dir, "mesh-chat.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMeshChatClientHTTPLoads(t *testing.T) {
	dir := writeMeshChat(t, `
client_socket_uids: [1001]
client_http:
  - port: 18080
    uids: [2001, 2002]
    target: gpu-node-1
    model: llama3
  - port: 18081
    uids: [2003]
    target: 7f3a9
`)
	c, err := LoadMeshChat(dir)
	if err != nil || len(c.ClientHTTP) != 2 {
		t.Fatalf("%+v %v", c, err)
	}
	e := c.ClientHTTP[0]
	if e.Port != 18080 || len(e.UIDs) != 2 || e.Target != "gpu-node-1" || e.Model != "llama3" || c.ClientHTTP[1].Model != "" {
		t.Errorf("entry wrong: %+v", e)
	}
}

func TestMeshChatClientHTTPIsValidatedStrictly(t *testing.T) {
	for name, body := range map[string]string{
		"port zero":        "client_http: [{port: 0, uids: [1], target: a}]",
		"port too high":    "client_http: [{port: 70000, uids: [1], target: a}]",
		"no uids":          "client_http: [{port: 18080, target: a}]",
		"empty uids":       "client_http: [{port: 18080, uids: [], target: a}]",
		"no target":        "client_http: [{port: 18080, uids: [1]}]",
		"address target":   "client_http: [{port: 18080, uids: [1], target: '100.64.0.2'}]",
		"v6 target":        "client_http: [{port: 18080, uids: [1], target: '::1'}]",
		"slash target":     "client_http: [{port: 18080, uids: [1], target: 'a/b'}]",
		"space target":     "client_http: [{port: 18080, uids: [1], target: 'a b'}]",
		"duplicate port":   "client_http: [{port: 18080, uids: [1], target: a}, {port: 18080, uids: [2], target: b}]",
		"control in model": "client_http: [{port: 18080, uids: [1], target: a, model: \"m\\n\"}]",
		"misspelled key":   "client_http: [{port: 18080, uids: [1], target: a, modle: m}]",
		"unknown top key":  "client_socket_uid: [1]",
	} {
		dir := writeMeshChat(t, body)
		c, err := LoadMeshChat(dir)
		if err == nil || len(c.ClientHTTP) != 0 || len(c.ClientSocketUIDs) != 0 {
			t.Errorf("%s: must fail closed to the deny-all default with an error: %+v %v", name, c, err)
		}
	}
}

func TestMeshChatClientHTTPHonoursTheSameTrustRules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	dir := writeMeshChat(t, "client_http: [{port: 18080, uids: [1], target: a}]")
	p := filepath.Join(dir, "mesh-chat.yaml")
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadMeshChat(dir); !errors.Is(err, ErrMeshChatConfigUntrusted) || len(c.ClientHTTP) != 0 {
		t.Fatalf("a writable file must not enable a lane: %+v %v", c, err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadMeshChat(dir); !errors.Is(err, ErrMeshChatConfigUntrusted) || len(c.ClientHTTP) != 0 {
		t.Fatalf("a writable directory must not enable a lane: %+v %v", c, err)
	}
}

func TestMeshChatClientHTTPCapsEntries(t *testing.T) {
	var b strings.Builder
	b.WriteString("client_http:\n")
	for i := 0; i < 17; i++ {
		fmt.Fprintf(&b, "  - {port: %d, uids: [1], target: a}\n", 9000+i)
	}
	if _, err := LoadMeshChat(writeMeshChat(t, b.String())); err == nil {
		t.Fatal("more than the maximum number of lanes must be refused")
	}
}

func TestMeshChatEmptyFileIsTheDefault(t *testing.T) {
	c, err := LoadMeshChat(writeMeshChat(t, ""))
	if err != nil || len(c.ClientSocketUIDs) != 0 || len(c.ClientHTTP) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestMeshChatClientHTTPRefusesPortsCitadelAlreadyUses(t *testing.T) {
	for _, port := range []int{8080, 8443, 8444, 7860, 8101} {
		body := fmt.Sprintf("client_http: [{port: %d, uids: [1], target: a}]", port)
		if c, err := LoadMeshChat(writeMeshChat(t, body)); err == nil || len(c.ClientHTTP) != 0 {
			t.Errorf("port %d belongs to a citadel listener and must be refused: %+v %v", port, c, err)
		}
	}
	if _, err := LoadMeshChat(writeMeshChat(t, "client_http: [{port: 18080, uids: [1], target: a}]")); err != nil {
		t.Errorf("an unclaimed port must load: %v", err)
	}
}

func TestMeshChatClientHTTPCapsModelLength(t *testing.T) {
	ok := "client_http: [{port: 18080, uids: [1], target: a, model: " + strings.Repeat("m", 256) + "}]"
	if _, err := LoadMeshChat(writeMeshChat(t, ok)); err != nil {
		t.Fatalf("a model at the cap must load: %v", err)
	}
	long := "client_http: [{port: 18080, uids: [1], target: a, model: " + strings.Repeat("m", 257) + "}]"
	if c, err := LoadMeshChat(writeMeshChat(t, long)); err == nil || len(c.ClientHTTP) != 0 {
		t.Fatalf("a model over the cap must be refused: %+v %v", c, err)
	}
}

func TestMeshChatTargetLengthCap(t *testing.T) {
	if !ValidMeshChatTarget(strings.Repeat("a", 128)) || ValidMeshChatTarget(strings.Repeat("a", 129)) {
		t.Error("target length cap not enforced at 128")
	}
}

// A lane port is refused when it sits on a managed engine or module port or in a
// range citadel or the platform allocate from, not just on a fixed listener.
func TestMeshChatClientHTTPRefusesDynamicAndEnginePorts(t *testing.T) {
	for name, port := range map[string]int{
		"engine (llamacpp)":      services.LlamacppHostPort,
		"module block (meeting)": services.MeetingdHostPort,
		"sglang":                 services.SGLangHostPort,
		"ollama":                 services.OllamaHostPort,
		"catalog apps, first":    services.AppsPortRangeStart,
		"catalog apps, last":     services.AppsPortRangeEnd,
		"app pods, first":        services.AppPodPortRangeStart,
		"app pods, last":         services.AppPodPortRangeEnd,
		"instances, first":       services.InstancePortRangeStart,
		"instances, last":        services.InstancePortRangeEnd,
	} {
		body := fmt.Sprintf("client_http: [{port: %d, uids: [1], target: a}]", port)
		if c, err := LoadMeshChat(writeMeshChat(t, body)); err == nil || len(c.ClientHTTP) != 0 {
			t.Errorf("%s: port %d must be refused: %+v %v", name, port, c, err)
		}
	}
	for _, port := range []int{services.AppsPortRangeStart - 1, services.AppPodPortRangeEnd + 1, services.InstancePortRangeStart - 1} {
		body := fmt.Sprintf("client_http: [{port: %d, uids: [1], target: a}]", port)
		if _, err := LoadMeshChat(writeMeshChat(t, body)); err != nil {
			t.Errorf("port %d just outside the ranges must load: %v", port, err)
		}
	}
}

func TestMeshChatLimitsAreBounded(t *testing.T) {
	c, err := LoadMeshChat(writeMeshChat(t, "max_in_flight: 16\nbody_read_timeout_seconds: 60\n"))
	if err != nil || c.MaxInFlight != 16 || c.BodyReadTimeoutSeconds != 60 {
		t.Fatalf("valid limits: %+v %v", c, err)
	}
	c, err = LoadMeshChat(writeMeshChat(t, fmt.Sprintf("max_in_flight: %d\nbody_read_timeout_seconds: %d\n", MaxMeshChatInFlight, MaxMeshChatBodyReadSeconds)))
	if err != nil || c.MaxInFlight != MaxMeshChatInFlight {
		t.Fatalf("limits at the bound must load: %+v %v", c, err)
	}
	for _, body := range []string{
		"max_in_flight: -1",
		fmt.Sprintf("max_in_flight: %d", MaxMeshChatInFlight+1),
		"body_read_timeout_seconds: -5",
		fmt.Sprintf("body_read_timeout_seconds: %d", MaxMeshChatBodyReadSeconds+1),
	} {
		if c, err := LoadMeshChat(writeMeshChat(t, body)); err == nil || c.MaxInFlight != 0 || c.BodyReadTimeoutSeconds != 0 {
			t.Errorf("%q must be refused with the deny-all default: %+v %v", body, c, err)
		}
	}
}
