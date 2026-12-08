package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// This implements the actual ContainerEngine boundary, but executes only this
// test binary. No daemon, registry, image pull, or browser is involved.
type platformFixtureEngine struct {
	info, image, calls string
	missing, podman    bool
}

func (e platformFixtureEngine) IsPodman() bool { return e.podman }
func (e platformFixtureEngine) Label() string  { return "fixture" }
func (e platformFixtureEngine) EngineCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestContainerPlatformEngineProcess$", "--"}, args...)...)
	data, _ := json.Marshal([]any{e.info, e.image, e.calls, e.missing})
	cmd.Env = append(os.Environ(), "CITADEL_PLATFORM_ENGINE_FIXTURE="+string(data), "GORACE=atexit_sleep_ms=0")
	return cmd
}

func TestContainerPlatformEngineProcess(t *testing.T) {
	data := os.Getenv("CITADEL_PLATFORM_ENGINE_FIXTURE")
	if data == "" {
		return
	}
	var fixture []json.RawMessage
	if err := json.Unmarshal([]byte(data), &fixture); err != nil {
		os.Exit(2)
	}
	var info, image, calls string
	var missing bool
	_ = json.Unmarshal(fixture[0], &info)
	_ = json.Unmarshal(fixture[1], &image)
	_ = json.Unmarshal(fixture[2], &calls)
	_ = json.Unmarshal(fixture[3], &missing)
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	previous, _ := os.ReadFile(calls)
	f, err := os.OpenFile(calls, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(2)
	}
	record, _ := json.Marshal(args)
	_, _ = fmt.Fprintln(f, string(record))
	_ = f.Close()
	switch {
	case args[0] == "info":
		fmt.Print(info)
	case args[0] == "pull":
	case args[0] == "image":
		if missing && !bytes.Contains(previous, []byte(`["pull",`)) {
			os.Exit(1)
		}
		if args[3] == imageLabelFormat {
			fmt.Print("1|1")
		} else {
			fmt.Print(image)
		}
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func TestContainerPlatformEngineCompatibility(t *testing.T) {
	const dockerInfo = `{"OSType":"linux","Architecture":"x86_64"}`
	const amd64Image = `{"Os":"linux","Architecture":"amd64"}`
	const arm64Image = `{"Os":"linux","Architecture":"arm64","Variant":"v8"}`
	for _, tc := range []struct {
		name, info, image     string
		missing, podman, pull bool
		wantErr, wantRef      string
	}{
		{name: "local single match", info: dockerInfo, image: amd64Image},
		{name: "local single arch mismatch", info: dockerInfo, image: arm64Image, wantErr: "does not match"},
		{name: "local single OS mismatch", info: dockerInfo, image: `{"os":"windows","architecture":"amd64"}`, wantErr: "does not match"},
		{name: "variant mismatch", info: dockerInfo, image: `{"os":"linux","architecture":"amd64","variant":"v3"}`, wantErr: "does not match"},
		{name: "unknown image platform", info: dockerInfo, image: `{}`, wantErr: "unknown"},
		{name: "unknown engine platform", info: `{}`, image: amd64Image, wantErr: "unknown"},
		{name: "podman arm64 baseline", podman: true, info: `{"host":{"os":"linux","arch":"aarch64"}}`, image: arm64Image},
		{name: "absent discovery", info: dockerInfo, image: amd64Image, missing: true, wantErr: "not yet known"},
		// The pull path pulls the pinned index for the engine platform; no
		// remote manifest is inspected, and the local image config is checked
		// after the pull (citadel-cli#1894).
		{name: "absent pulls the pinned index", info: dockerInfo, image: amd64Image, missing: true, pull: true, wantRef: testImage},
		{name: "absent wrong-platform image", info: dockerInfo, image: arm64Image, missing: true, pull: true, wantErr: "does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			e := platformFixtureEngine{tc.info, tc.image, calls, tc.missing, tc.podman}
			r := newContainerRunner(BrowserRuntimeConfig{Engine: e, Image: testImage})
			r.uid, r.gid = 1000, 1000
			err := r.healthy(tc.pull)
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
			if tc.wantRef != "" && r.imageForRun() != tc.wantRef {
				t.Fatalf("selected %s, want %s", r.imageForRun(), tc.wantRef)
			}
			record, _ := os.ReadFile(calls)
			if !tc.pull && bytes.Contains(record, []byte(`["pull",`)) {
				t.Fatalf("discovery must stay local: %s", record)
			}
			if tc.wantRef != "" && !bytes.Contains(record, []byte(`["pull","--platform","linux/amd64","`+tc.wantRef+`"]`)) {
				t.Fatalf("pull must use the engine platform and the pinned index: %s", record)
			}
			if bytes.Contains(record, []byte(`["manifest",`)) {
				t.Fatalf("the local manifest store must not be consulted: %s", record)
			}
		})
	}
}

// Item 1 (citadel-cli#1894): the digest pin is enforced on every path, not
// only the pull path. An unpinned or malformed ref is refused before any
// engine call, whether the image is present locally or absent.
func TestContainerHealthRefusesUnpinnedImageEverywhere(t *testing.T) {
	for _, ref := range []string{
		"ghcr.io/aceteam-ai/browser-runtime:latest",
		"ghcr.io/aceteam-ai/browser-runtime@sha256:bad",
		"ghcr.io/aceteam-ai/browser-runtime@sha512:" + strings.Repeat("a", 64),
	} {
		for _, pull := range []bool{false, true} {
			for _, present := range []bool{true, false} {
				f := &fakeEngine{}
				if !present {
					f.failOn = "image inspect"
				}
				r := newTestRunner(f, false)
				r.image = ref
				err := r.healthy(pull)
				if err == nil || !strings.Contains(err.Error(), "pinned") {
					t.Fatalf("ref %q pull=%v present=%v: got %v, want a pin refusal", ref, pull, present, err)
				}
				if len(f.calls) != 0 {
					t.Fatalf("ref %q must be refused before any engine call: %v", ref, f.calls)
				}
			}
		}
	}
}

// Item 3 (citadel-cli#1894): concurrent health checks share a single in-flight
// pull instead of pulling in parallel; the health cache lock is not held
// across the pull.
func TestContainerHealthPullsOnceConcurrently(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	e := platformFixtureEngine{`{"OSType":"linux","Architecture":"x86_64"}`, `{"Os":"linux","Architecture":"amd64"}`, calls, true, false}
	r := newContainerRunner(BrowserRuntimeConfig{Engine: e, Image: testImage})
	r.uid, r.gid = 1000, 1000
	errs := make([]error, 6)
	var wg sync.WaitGroup
	for i := 0; i < len(errs); i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); errs[i] = r.healthy(true) }(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("healthy %d: %v", i, err)
		}
	}
	record, _ := os.ReadFile(calls)
	if n := bytes.Count(record, []byte(`["pull",`)); n > 1 {
		t.Fatalf("concurrent health checks pulled %d times, want at most 1: %s", n, record)
	}
}

// Item 4 (citadel-cli#1894): a pinned index present locally for the wrong
// platform is re-pulled for the engine platform when pulling is allowed, and
// the check stays fail-closed (no pull) when it is not.
func TestContainerHealthRepullsWrongPlatformImage(t *testing.T) {
	wrap := func(f *fakeEngine, r *containerRunner) *bool {
		pulled := new(bool)
		base := r.eng
		r.eng = func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "pull" {
				*pulled = true
			}
			if args[0] == "image" && args[3] == "{{json .}}" && !*pulled {
				// Present locally, but pulled for emulation.
				return `{"Os":"linux","Architecture":"arm64","Variant":"v8"}`, nil
			}
			return base(ctx, args...)
		}
		return pulled
	}
	// Fail closed: without a pull the wrong-platform image is refused.
	f := &fakeEngine{}
	r := newTestRunner(f, false)
	wrap(f, r)
	err := r.healthy(false)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("got %v, want a platform refusal", err)
	}
	if f.has("pull") != 0 {
		t.Fatalf("discovery must not pull: %v", f.calls)
	}
	// With pulls allowed the image is re-pulled for the engine platform and
	// then passes the local config check.
	f2 := &fakeEngine{}
	r2 := newTestRunner(f2, false)
	wrap(f2, r2)
	if err := r2.healthy(true); err != nil {
		t.Fatal(err)
	}
	if f2.has("pull", "--platform", "linux/amd64", testImage) != 1 {
		t.Fatalf("wrong-platform image must be re-pulled once for the engine platform: %v", f2.calls)
	}
	if r2.imageForRun() != testImage {
		t.Fatalf("selected %s, want the pinned index", r2.imageForRun())
	}
}

func TestContainerPlatformFallbackLogsOnce(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%v", missing), func(t *testing.T) {
			f := &fakeEngine{}
			r := newTestRunner(f, false)
			base := r.eng
			r.eng = func(ctx context.Context, args ...string) (string, error) {
				if args[0] == "image" && missing {
					return "", fmt.Errorf("not present")
				}
				if args[0] == "image" && args[3] == "{{json .}}" {
					return `{"Os":"linux","Architecture":"arm64"}`, nil
				}
				return base(ctx, args...)
			}
			var output bytes.Buffer
			writer := log.Writer()
			log.SetOutput(&output)
			defer log.SetOutput(writer)
			n := 0
			s := &selectingRunner{host: markerRunner{"host", &n}, container: r}
			for i := 0; i < 3; i++ {
				if s.useContainer(true) {
					t.Fatal("must fall back")
				}
			}
			if s.Name() != "host" {
				t.Fatal("must discover host")
			}
			if strings.Count(output.String(), "using the host browser runner") != 1 {
				t.Fatalf("must log once: %s", &output)
			}
			// The fallback may pull at most once (the cached failure keeps the
			// repeats local), but must never launch or create a network.
			if f.has("pull") > 1 || f.has("run") != 0 || f.has("network", "create") != 0 {
				t.Fatalf("fallback must not launch: %v", f.calls)
			}
		})
	}
}

func TestContainerPlatformUnknownDiscoveryCanBeExplicitlyRetried(t *testing.T) {
	f := &fakeEngine{failOn: "image inspect"}
	r := newTestRunner(f, false)
	if err := r.healthy(false); err != errContainerImageUnknown {
		t.Fatal(err)
	}
	f.failOn = ""
	if err := r.healthy(true); err != nil {
		t.Fatal("unknown discovery must not poison explicit retry:", err)
	}
}

func TestContainerPlatformSelectionPullsAbsentCompatibleImage(t *testing.T) {
	for _, compatible := range []bool{true, false} {
		t.Run(fmt.Sprintf("compatible=%v", compatible), func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			arch := "amd64"
			if !compatible {
				arch = "arm64"
			}
			image := fmt.Sprintf(`{"os":"linux","architecture":%q}`, arch)
			e := platformFixtureEngine{`{"OSType":"linux","Architecture":"amd64"}`, image, calls, true, false}
			r := newContainerRunner(BrowserRuntimeConfig{Engine: e, Image: testImage})
			r.uid, r.gid = 1000, 1000
			n := 0
			s := &selectingRunner{host: markerRunner{"host", &n}, container: r}
			if s.Name() != "host" {
				t.Fatal("local discovery must not promise an absent image")
			}
			before, _ := os.ReadFile(calls)
			if bytes.Contains(before, []byte(`["pull",`)) {
				t.Fatal("discovery must stay local")
			}
			if s.useContainer(false) {
				t.Fatal("local-mode selection must not use containers")
			}
			if got := s.useContainer(true); got != compatible {
				t.Fatalf("per-launch selection=%v, want %v", got, compatible)
			}
			record, _ := os.ReadFile(calls)
			if !bytes.Contains(record, []byte(`["pull",`)) {
				t.Fatalf("the admission path must pull the absent image: %s", record)
			}
			if compatible {
				if r.imageForRun() != testImage || !s.useContainer(true) || s.Name() != r.Name() {
					t.Fatal("pulled image must become and remain selectable")
				}
				after, _ := os.ReadFile(calls)
				if bytes.Count(after, []byte(`["pull",`)) != 1 {
					t.Fatalf("healthy selection must not pull twice: %s", after)
				}
			}
		})
	}
}

// The session runs the pinned index ref: the engine resolved the platform
// child at pull time, so no child digest is computed from a remote manifest.
func TestContainerPlatformRunsPinnedIndexAfterPull(t *testing.T) {
	f := &fakeEngine{}
	r := newTestRunner(f, false)
	base := r.eng
	pulled := false
	r.eng = func(ctx context.Context, args ...string) (string, error) {
		switch args[0] {
		case "pull":
			if args[len(args)-1] != testImage {
				t.Fatalf("wrong pull: %v", args)
			}
			pulled = true
		case "image":
			if !pulled && args[3] == imageLabelFormat {
				return "", fmt.Errorf("not present")
			}
		}
		return base(ctx, args...)
	}
	if _, err := r.Launch(profileFor(t), "", LaunchOptions{UseContainer: true}); err != nil {
		t.Fatal(err)
	}
	if f.has("pull", "--platform", "linux/amd64", testImage) != 1 {
		t.Fatalf("must pull the pinned index for the engine platform: %v", f.calls)
	}
	for _, args := range f.calls {
		if args[0] == "run" {
			if args[len(args)-1] != testImage {
				t.Fatalf("must run the pinned index, not a computed child: %v", args)
			}
			return
		}
	}
	t.Fatal("missing fake run")
}
