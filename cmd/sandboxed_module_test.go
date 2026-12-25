package cmd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

func TestStrictSandboxManifestExposure(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	custom := write("custom.yml", "services:\n  custom:\n    ports:\n      - '0.0.0.0:8000:8000'\n")
	m := &CitadelManifest{Services: []Service{{Name: "ollama", Bind: "all"}, {Name: "custom", ComposeFile: custom}}}
	got, err := strictExposedManifestServices(m, dir)
	if err != nil || !reflect.DeepEqual(got, []string{"ollama", "custom"}) {
		t.Fatalf("exposed=%v err=%v", got, err)
	}
	for _, tc := range []struct {
		name    string
		service Service
		content string
	}{
		{"invalid bind", Service{Name: "ollama", Bind: "typo"}, ""},
		{"missing compose", Service{Name: "custom", ComposeFile: "missing.yml"}, ""},
		{"absolute compose", Service{Name: "custom", ComposeFile: "/missing.yml"}, ""},
		{"corrupt compose", Service{Name: "custom", ComposeFile: "bad.yml"}, "services: ["},
		{"unknown port", Service{Name: "custom", ComposeFile: "bad.yml"}, "services:\n  custom:\n    ports:\n      - [8000, 8000]\n"},
		{"unknown network", Service{Name: "custom", ComposeFile: "bad.yml"}, "services:\n  custom:\n    network_mode: strange\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.content != "" {
				tc.service.ComposeFile = write("bad.yml", tc.content)
			}
			if _, err := strictExposedManifestServices(&CitadelManifest{Services: []Service{tc.service}}, dir); err == nil {
				t.Fatal("ambiguous configuration must refuse")
			}
		})
	}
	for _, content := range []string{
		"services:\n  custom:\n    network_mode: host\n",
		"services:\n  custom:\n    ports:\n      - target: 8000\n        published: 8000\n",
		"services:\n  custom:\n    ports:\n      - '8000'\n",
	} {
		unsafe, err := strictComposeHostExposure(content, nil, "", "")
		if err != nil || !unsafe {
			t.Fatalf("content %q: unsafe=%v err=%v", content, unsafe, err)
		}
	}
	t.Setenv(services.EnvOllamaBind, "")
	got, err = strictExposedManifestServices(&CitadelManifest{Services: []Service{{Name: "ollama"}}}, dir)
	if err != nil || len(got) != 0 {
		t.Fatalf("default embedded bind exposed=%v err=%v", got, err)
	}
	// An ambient bind must override the embedded loopback default.
	t.Setenv(services.EnvOllamaBind, "0.0.0.0")
	got, err = strictExposedManifestServices(&CitadelManifest{Services: []Service{{Name: "ollama"}}}, dir)
	if err != nil || !reflect.DeepEqual(got, []string{"ollama"}) {
		t.Fatalf("ambient bind exposed=%v err=%v", got, err)
	}
	// A sibling env file can affect Compose interpolation when manifest bind
	// is unset; the guard must not assume the template's safe default.
	t.Setenv(services.EnvOllamaBind, "")
	composeFile := write("ollama.yml", services.ServiceMap["ollama"])
	write("ollama.env", services.EnvOllamaBind+"=0.0.0.0\n")
	if _, err := strictExposedManifestServices(&CitadelManifest{Services: []Service{{Name: "ollama", ComposeFile: composeFile}}}, dir); err == nil {
		t.Fatal("env-file bind must not clear the guard")
	}
}

func TestInspectHostExposure(t *testing.T) {
	for _, tc := range []struct {
		name, raw       string
		unsafe, wantErr bool
	}{
		{"wildcard", inspectJSON("bridge", "0.0.0.0"), true, false},
		{"podman wildcard", inspectJSON("bridge", ""), true, false},
		{"loopback", inspectJSON("bridge", "127.0.0.1"), false, false},
		{"host network", inspectJSON("host", "127.0.0.1"), true, false},
		{"host network without ports", `[{"State":{"Running":true},"HostConfig":{"NetworkMode":"host"},"NetworkSettings":{}}]`, true, false},
		{"malformed", "[]", false, true},
		{"incomplete", `[{}]`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsafe, err := inspectHostExposure([]byte(tc.raw))
			if unsafe != tc.unsafe || (err != nil) != tc.wantErr {
				t.Fatalf("unsafe=%v err=%v", unsafe, err)
			}
		})
	}
	if _, err := runningHostExposures(context.Background(), "does-not-exist-sandbox-runtime"); err == nil || !strings.Contains(err.Error(), "list") {
		t.Fatalf("runtime failure = %v", err)
	}
}

func TestRunningHostExposuresIncludesUnlistedContainers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell runtime fixture")
	}
	dir := t.TempDir()
	engine := filepath.Join(dir, "engine")
	script := "#!/bin/sh\nif [ \"$1\" = ps ]; then echo unlisted; exit 0; fi\nif [ \"$1\" = inspect ]; then echo '" + inspectJSON("bridge", "0.0.0.0") + "'; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(engine, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	got, err := runningHostExposures(context.Background(), engine)
	if err != nil || !reflect.DeepEqual(got, []string{"running container"}) {
		t.Fatalf("exposure=%v err=%v", got, err)
	}
	if err := os.WriteFile(engine, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := runningHostExposures(context.Background(), engine); err == nil {
		t.Fatal("runtime list failure must refuse")
	}
	if err := os.WriteFile(engine, []byte("#!/bin/sh\nif [ \"$1\" = ps ]; then echo unlisted; else echo '{}'; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := runningHostExposures(context.Background(), engine); err == nil {
		t.Fatal("incomplete runtime inspection must refuse")
	}
}

func inspectJSON(mode, ip string) string {
	return `[{"State":{"Running":true},"HostConfig":{"NetworkMode":"` + mode + `"},"NetworkSettings":{"Ports":{"8000/tcp":[{"HostIp":"` + ip + `","HostPort":"8000"}]}}}]`
}
