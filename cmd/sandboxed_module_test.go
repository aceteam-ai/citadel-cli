package cmd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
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
		{"native with compose", Service{Name: "custom", Type: "native", ComposeFile: custom}, ""},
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
		unsafe, err := strictComposeHostExposure(content, nil, "", "", false)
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
	got, err = strictExposedManifestServices(&CitadelManifest{Services: []Service{{Name: "ollama", ComposeFile: composeFile}}}, dir)
	if err != nil || !reflect.DeepEqual(got, []string{"ollama"}) {
		t.Fatalf("env-file wildcard bind exposed=%v err=%v", got, err)
	}
}

func TestStrictSandboxShortPortBindInterpolation(t *testing.T) {
	key := services.EnvOllamaBind
	for _, tc := range []struct {
		name, port, key string
		unsafe, wantErr bool
	}{
		{"allowed default", "${" + key + ":-127.0.0.1}:11434:11434", key, false, false},
		{"allowed bare token", "${" + key + "}:11434:11434", key, false, false},
		{"variable prefix", "${" + key + "_ALT:-127.0.0.1}:11434:11434", key, false, true},
		{"variable in host port", "${OTHER_IP:-127.0.0.1}:${" + key + "}:11434", key, false, true},
		{"alternate operator", "${" + key + ":+0.0.0.0}:11434:11434", key, false, true},
		{"literal loopback with host port variable", "127.0.0.1:${HOST_PORT}:11434", "", false, false},
		{"literal wildcard with host port variable", "0.0.0.0:${HOST_PORT}:11434", "", true, false},
		{"host port variable without IP", "${HOST_PORT}:11434", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := "services:\n  service:\n    ports:\n      - '" + tc.port + "'\n"
			unsafe, err := strictComposeHostExposure(content, map[string]string{key: "127.0.0.1"}, "", tc.key, false)
			if unsafe != tc.unsafe || (err != nil) != tc.wantErr {
				t.Fatalf("unsafe=%v err=%v", unsafe, err)
			}
		})
	}
	for _, name := range []string{"kokoro", "omnivoice", "sanotts"} {
		t.Run(name, func(t *testing.T) {
			got, err := strictExposedManifestServices(&CitadelManifest{Services: []Service{{Name: name}}}, t.TempDir())
			if err != nil || len(got) != 0 {
				t.Fatalf("embedded loopback service exposed=%v err=%v", got, err)
			}
		})
	}
}

func TestStrictSandboxComposeEnvFiles(t *testing.T) {
	key := services.EnvOllamaBind
	for _, tc := range []struct {
		name, envName, envContent, manifestBind string
		unsafe                                  bool
	}{
		{"unrelated sibling env", "ollama.env", "MODEL=small\n", "", false},
		{"unrelated project env", ".env", "IMAGE_TAG=local\n", "", false},
		{"wildcard sibling env", "ollama.env", key + "=0.0.0.0\n", "", true},
		{"wildcard project env", ".env", key + "=0.0.0.0\n", "", true},
		{"exported wildcard env", "ollama.env", "export  " + key + "=0.0.0.0\n", "", true},
		{"quoted loopback env", "ollama.env", key + "='127.0.0.1'\n", "", false},
		{"explicit manifest bind", "ollama.env", key + "=0.0.0.0\n", "loopback", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "ollama.yml"), []byte(services.ServiceMap["ollama"]), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tc.envName), []byte(tc.envContent), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(key, "")
			got, err := strictExposedManifestServices(&CitadelManifest{Services: []Service{{Name: "ollama", Bind: tc.manifestBind, ComposeFile: "ollama.yml"}}}, dir)
			if err != nil || (len(got) > 0) != tc.unsafe {
				t.Fatalf("exposed=%v err=%v", got, err)
			}
		})
	}
	t.Run("literal host IP with image tag env", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "tei.yml"), []byte(services.ServiceMap["tei"]), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tei.env"), []byte("IMAGE_TAG=local\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := strictExposedManifestServices(&CitadelManifest{Services: []Service{{Name: "tei", ComposeFile: "tei.yml"}}}, dir)
		if err != nil || len(got) != 0 {
			t.Fatalf("literal host IP exposed=%v err=%v", got, err)
		}
	})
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
	if _, err := runningHostExposures(context.Background(), catalog.ContainerRuntime{EngineBin: "does-not-exist-sandbox-runtime"}); err == nil || !strings.Contains(err.Error(), "list") {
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
	rt := catalog.ContainerRuntime{EngineBin: engine}
	got, err := runningHostExposures(context.Background(), rt)
	if err != nil || !reflect.DeepEqual(got, []string{"running container"}) {
		t.Fatalf("exposure=%v err=%v", got, err)
	}
	if err := os.WriteFile(engine, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := runningHostExposures(context.Background(), rt); err == nil {
		t.Fatal("runtime list failure must refuse")
	}
	if err := os.WriteFile(engine, []byte("#!/bin/sh\nif [ \"$1\" = ps ]; then echo unlisted; else echo '{}'; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := runningHostExposures(context.Background(), rt); err == nil {
		t.Fatal("incomplete runtime inspection must refuse")
	}
}

func inspectJSON(mode, ip string) string {
	return `[{"State":{"Running":true},"HostConfig":{"NetworkMode":"` + mode + `"},"NetworkSettings":{"Ports":{"8000/tcp":[{"HostIp":"` + ip + `","HostPort":"8000"}]}}}]`
}
