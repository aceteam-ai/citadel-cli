package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// This implements the actual ContainerEngine boundary, but executes only this
// test binary. No daemon, registry, image pull, or browser is involved.
type platformFixtureEngine struct {
	info, image string
	calls       string
	missing     bool
	podman      bool
	// after, when set, is the image metadata reported once a pull has been
	// recorded: what pulling the pinned index provides (citadel-cli#1894).
	after string
	// gate, when set, is a file path the pull command waits for the removal of,
	// holding the pull open so tests can observe concurrent health checks
	// against a pull in flight. A "<gate>.started" marker file is created when
	// the pull starts. The pull call is recorded only once it completes, so a
	// concurrent image inspect still sees the image as absent while the gate
	// is held.
	gate string
}

func (e platformFixtureEngine) IsPodman() bool { return e.podman }
func (e platformFixtureEngine) Label() string  { return "fixture" }
func (e platformFixtureEngine) EngineCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestContainerPlatformEngineProcess$", "--"}, args...)...)
	data, _ := json.Marshal([]any{e.info, e.image, e.calls, e.missing, e.after, e.gate})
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
	var info, image, calls, after, gate string
	var missing bool
	_ = json.Unmarshal(fixture[0], &info)
	_ = json.Unmarshal(fixture[1], &image)
	_ = json.Unmarshal(fixture[2], &calls)
	_ = json.Unmarshal(fixture[3], &missing)
	if len(fixture) > 4 {
		_ = json.Unmarshal(fixture[4], &after)
	}
	if len(fixture) > 5 {
		_ = json.Unmarshal(fixture[5], &gate)
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	previous, _ := os.ReadFile(calls)
	record := func() {
		f, err := os.OpenFile(calls, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(2)
		}
		rec, _ := json.Marshal(args)
		_, _ = fmt.Fprintln(f, string(rec))
		_ = f.Close()
	}
	switch {
	case args[0] == "info":
		record()
		fmt.Print(info)
	case args[0] == "pull":
		if gate != "" {
			// Hold the pull open until the gate file is removed so the test can
			// run concurrent health checks against a pull in flight.
			_ = os.WriteFile(gate+".started", []byte("1"), 0o600)
			deadline := time.Now().Add(60 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(gate); os.IsNotExist(err) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		record()
	case args[0] == "image":
		record()
		if missing && !bytes.Contains(previous, []byte(`["pull",`)) {
			os.Exit(1)
		}
		switch {
		case args[3] == imageLabelFormat:
			fmt.Print("1|1")
		case after != "" && bytes.Contains(previous, []byte(`["pull",`)):
			fmt.Print(after)
		default:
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
			e := platformFixtureEngine{info: tc.info, image: tc.image, calls: calls, missing: tc.missing, podman: tc.podman}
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
// engine call, whether the image is present locally or absent. The refusal is
// observed through the ContainerEngine seam: the fixture records every engine
// call it receives, and none may arrive.
func TestContainerHealthRefusesUnpinnedImageEverywhere(t *testing.T) {
	for _, ref := range []string{
		"ghcr.io/aceteam-ai/browser-runtime:latest",
		"ghcr.io/aceteam-ai/browser-runtime@sha256:bad",
		"ghcr.io/aceteam-ai/browser-runtime@sha512:" + strings.Repeat("a", 64),
		"ghcr.io/aceteam-ai/browser-runtime@sha256:" + strings.ToUpper(strings.Repeat("a", 64)),
		"@sha256:" + strings.Repeat("a", 64),
	} {
		for _, pull := range []bool{false, true} {
			calls := filepath.Join(t.TempDir(), "calls")
			e := platformFixtureEngine{info: `{"OSType":"linux","Architecture":"x86_64"}`, image: `{"Os":"linux","Architecture":"amd64"}`, calls: calls}
			r := newContainerRunner(BrowserRuntimeConfig{Engine: e, Image: ref})
			r.uid, r.gid = 1000, 1000
			err := r.healthy(pull)
			if err == nil || !strings.Contains(err.Error(), "pinned") {
				t.Fatalf("ref %q pull=%v: got %v, want a pin refusal", ref, pull, err)
			}
			if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) {
				record, _ := os.ReadFile(calls)
				t.Fatalf("ref %q pull=%v must be refused before any engine call: %s", ref, pull, record)
			}
		}
	}
}

// Item 3 (citadel-cli#1894): concurrent health checks share a single in-flight
// pull instead of pulling in parallel, and the health cache lock is not held
// across the pull: a concurrent discovery check returns immediately behind a
// held pull, does not poison the cache, and the concurrent healthy(true)
// callers all succeed with exactly one pull.
func TestContainerHealthPullsOnceConcurrently(t *testing.T) {
	dir := t.TempDir()
	calls, gate := filepath.Join(dir, "calls"), filepath.Join(dir, "gate")
	e := platformFixtureEngine{info: `{"OSType":"linux","Architecture":"x86_64"}`, image: `{"Os":"linux","Architecture":"amd64"}`, calls: calls, missing: true, gate: gate}
	r := newContainerRunner(BrowserRuntimeConfig{Engine: e, Image: testImage})
	r.uid, r.gid = 1000, 1000
	if err := os.WriteFile(gate, []byte("hold"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The first healthy(true) starts and blocks inside the held pull.
	first := make(chan error, 1)
	go func() { first <- r.healthy(true) }()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(gate + ".started"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(gate + ".started"); err != nil {
		t.Fatal("the first pull never started")
	}
	// A concurrent discovery check returns immediately behind the held pull
	// (it would hang if the health lock were held across the pull) and does not
	// cache its result, so the cache stays unpolluted for healthy(true).
	disco := make(chan error, 1)
	go func() { disco <- r.healthy(false) }()
	select {
	case err := <-disco:
		if !errors.Is(err, errContainerImageUnknown) {
			t.Fatalf("concurrent discovery: got %v, want the not-yet-known refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent healthy(false) blocked behind the in-flight pull")
	}
	r.mu.Lock()
	poisoned := !r.healthAt.IsZero()
	r.mu.Unlock()
	if poisoned {
		t.Fatal("the concurrent healthy(false) poisoned the health cache")
	}
	// Concurrent healthy(true) callers block until the pull is released, then
	// all succeed.
	const concurrent = 4
	errs := make([]error, concurrent)
	var wg sync.WaitGroup
	allDone := make(chan struct{})
	go func() {
		defer close(allDone)
		for i := 0; i < concurrent; i++ {
			wg.Add(1)
			go func(i int) { defer wg.Done(); errs[i] = r.healthy(true) }(i)
		}
		wg.Wait()
	}()
	select {
	case <-allDone:
		t.Fatal("concurrent healthy(true) callers finished before the pull was released")
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	<-allDone
	if err := <-first; err != nil {
		t.Fatalf("first healthy(true): %v", err)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("healthy(true) %d: %v", i, err)
		}
	}
	record, _ := os.ReadFile(calls)
	if n := bytes.Count(record, []byte(`["pull",`)); n != 1 {
		t.Fatalf("concurrent health checks pulled %d times, want exactly 1: %s", n, record)
	}
}

// Item 4 (citadel-cli#1894): a pinned index present locally for the wrong
// platform fails the check closed (no pull) when pulling is not allowed, and
// the SAME runner re-pulls it once for the engine platform and succeeds when
// pulling is allowed within the health TTL: the discovery refusal is not
// cached, so healthy(true) is not answered from a poisoned cache.
func TestContainerHealthRepullsWrongPlatformImage(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	e := platformFixtureEngine{
		info:  `{"OSType":"linux","Architecture":"x86_64"}`,
		image: `{"Os":"linux","Architecture":"arm64","Variant":"v8"}`, // present locally, wrong platform
		after: `{"Os":"linux","Architecture":"amd64"}`,                // what the re-pull provides
		calls: calls,
	}
	r := newContainerRunner(BrowserRuntimeConfig{Engine: e, Image: testImage})
	r.uid, r.gid = 1000, 1000
	// Fail closed: discovery refuses the wrong-platform image and never pulls.
	err := r.healthy(false)
	if !errors.Is(err, errImagePlatformMismatch) {
		t.Fatalf("got %v, want a platform mismatch refusal", err)
	}
	record, _ := os.ReadFile(calls)
	if bytes.Contains(record, []byte(`["pull",`)) {
		t.Fatalf("discovery must not pull: %s", record)
	}
	// The same runner, within the health TTL, re-pulls once for the engine
	// platform and then passes the local config check.
	if err := r.healthy(true); err != nil {
		t.Fatalf("healthy(true) after a discovery refusal: %v", err)
	}
	record, _ = os.ReadFile(calls)
	if n := bytes.Count(record, []byte(`["pull",`)); n != 1 {
		t.Fatalf("wrong-platform image pulled %d times, want exactly 1: %s", n, record)
	}
	if !bytes.Contains(record, []byte(`["pull","--platform","linux/amd64","`+testImage+`"]`)) {
		t.Fatalf("the re-pull must use the engine platform and the pinned index: %s", record)
	}
	if r.imageForRun() != testImage {
		t.Fatalf("selected %s, want the pinned index", r.imageForRun())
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
			e := platformFixtureEngine{info: `{"OSType":"linux","Architecture":"amd64"}`, image: image, calls: calls, missing: true}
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
