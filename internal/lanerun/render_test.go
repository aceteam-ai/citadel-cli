package lanerun

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

func testInput(t *testing.T) RenderInput {
	t.Helper()
	root := t.TempDir()
	return RenderInput{
		Entry: claudeEntry(t), Binary: filepath.Join(root, "bin", "harness"), RunID: "lane-0123456789abcdef",
		Model: "synthetic-model-1", BaseURL: "http://127.0.0.1:4010", HarnessKey: "standin-key-0000",
		Dirs: RunDirs{Home: filepath.Join(root, "home"), Config: filepath.Join(root, "cfg"),
			Tmp: filepath.Join(root, "tmp"), Work: filepath.Join(root, "work")},
		Path: "/usr/bin",
	}
}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestRenderPinsEveryRegistryModelVariable(t *testing.T) {
	withApprovalRow(t, "claude", "--synthetic-approval", "mode")
	in := testInput(t)
	out, r := Render(in)
	if r != nil {
		t.Fatal(r)
	}
	env := envMap(out.Env)
	models := in.Entry.Gateway.Models
	if len(models) < 10 {
		t.Fatalf("the entry binds only %d model variables", len(models))
	}
	for _, m := range models {
		if env[m.Binding.Name] != in.Model {
			t.Errorf("model variable for role %s is %q, want the pinned model", m.Role, env[m.Binding.Name])
		}
	}
}

func TestRenderValuesComeFromTheRunnerAndNamesFromTheRegistry(t *testing.T) {
	withApprovalRow(t, "claude", "--synthetic-approval", "mode")
	in := testInput(t)
	out, r := Render(in)
	if r != nil {
		t.Fatal(r)
	}
	env := envMap(out.Env)
	e := in.Entry
	if env[e.Gateway.BaseURL.Name] != in.BaseURL || env[e.Gateway.APIKey.Name] != in.HarnessKey {
		t.Fatal("base url or stand-in key not rendered")
	}
	if env[e.ConfigIsolation.ConfigDir.Name] != in.Dirs.Config {
		t.Fatal("config dir not relocated to the per-run directory")
	}
	if env[e.ConfigIsolation.DisableAutoupdate.Name] != e.ConfigIsolation.DisableAutoupdate.Value {
		t.Fatal("autoupdate switch not rendered")
	}
	if env[e.Gateway.TraceHeader.Name] != TraceHeaderName+": "+in.RunID {
		t.Fatalf("trace header = %q", env[e.Gateway.TraceHeader.Name])
	}
	if env["HOME"] != in.Dirs.Home || env["TMPDIR"] != in.Dirs.Tmp || env[RunMarkerEnv] != in.RunID {
		t.Fatal("runner environment missing")
	}
	// The environment is exactly the runner base plus registry names: nothing
	// from the process environment can appear.
	allowed := map[string]bool{"HOME": true, "PATH": true, "TMPDIR": true, "LANG": true, "TERM": true, "NO_COLOR": true, "CI": true, RunMarkerEnv: true,
		e.Gateway.BaseURL.Name: true, e.Gateway.APIKey.Name: true, e.Gateway.TraceHeader.Name: true,
		e.ConfigIsolation.ConfigDir.Name: true, e.ConfigIsolation.DisableAutoupdate.Name: true}
	for _, m := range e.Gateway.Models {
		allowed[m.Binding.Name] = true
	}
	for k := range env {
		if !allowed[k] {
			t.Errorf("unexpected variable %s", k)
		}
	}
}

func TestRenderArgvIsTransportTableFlagsApprovalRowAndFixedPrompt(t *testing.T) {
	withApprovalRow(t, "claude", "--synthetic-approval", "mode")
	in := testInput(t)
	out, r := Render(in)
	if r != nil {
		t.Fatal(r)
	}
	prefix, _ := harnessregistry.TransportArgs(in.Entry.Headless)
	want := append([]string(nil), prefix...)
	want = append(want, in.Entry.Instructions.Disable.Name, "--synthetic-approval", "mode", fixedPrompt)
	if strings.Join(out.Args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv = %q, want %q", out.Args, want)
	}
	if out.Path != in.Binary {
		t.Fatal("the executable is not the checked path")
	}
	// Keeping the repository's own instructions drops only that flag.
	in.KeepRepoInstructions = true
	kept, _ := Render(in)
	for _, a := range kept.Args {
		if a == in.Entry.Instructions.Disable.Name {
			t.Fatal("instruction disable flag rendered although the profile keeps repo instructions")
		}
	}
}

func TestRenderDoesNotPutTaskOrModelOrKeyInArgv(t *testing.T) {
	withApprovalRow(t, "claude", "--synthetic-approval", "mode")
	in := testInput(t)
	out, _ := Render(in)
	joined := strings.Join(out.Args, " ")
	for _, v := range []string{in.Model, in.HarnessKey, in.BaseURL, in.RunID} {
		if strings.Contains(joined, v) {
			t.Fatalf("argv carries %q", v)
		}
	}
}

func TestRenderRefusals(t *testing.T) {
	withApprovalRow(t, "claude", "--synthetic-approval", "mode")
	cases := map[string]struct {
		edit func(*RenderInput)
		want Reason
	}{
		"bad run id":        {func(in *RenderInput) { in.RunID = "lane-1\nX: y" }, ReasonRenderInvalid},
		"bad model":         {func(in *RenderInput) { in.Model = "m\nX=1" }, ReasonRenderInvalid},
		"public http":       {func(in *RenderInput) { in.BaseURL = "http://example.test" }, ReasonRenderInvalid},
		"userinfo":          {func(in *RenderInput) { in.BaseURL = "https://u:p@example.test" }, ReasonRenderInvalid},
		"query":             {func(in *RenderInput) { in.BaseURL = "https://example.test/?k=v" }, ReasonRenderInvalid},
		"empty key":         {func(in *RenderInput) { in.HarnessKey = "" }, ReasonRenderInvalid},
		"relative dir":      {func(in *RenderInput) { in.Dirs.Config = "cfg" }, ReasonRenderInvalid},
		"relative binary":   {func(in *RenderInput) { in.Binary = "claude" }, ReasonRenderInvalid},
		"unsupported entry": {func(in *RenderInput) { in.Entry = unsupportedEntry(t) }, ReasonGatewayWireUnsupported},
		"nil entry":         {func(in *RenderInput) { in.Entry = nil }, ReasonHarnessUnknown},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			in := testInput(t)
			c.edit(&in)
			if _, r := Render(in); r == nil || r.Reason != c.want {
				t.Fatalf("got %v, want %s", r, c.want)
			}
		})
	}
}

func unsupportedEntry(t *testing.T) *harnessregistry.Entry {
	t.Helper()
	reg, err := harnessregistry.Default()
	if err != nil {
		t.Fatal(err)
	}
	e, _ := reg.Lookup("codex")
	return e
}

func TestRenderRefusesWithoutAVerifiedApprovalRow(t *testing.T) {
	in := testInput(t) // no approval row installed
	if _, r := Render(in); r == nil || r.Reason != ReasonApprovalUnverified {
		t.Fatalf("got %v", r)
	}
	for id := range approvalArgs {
		t.Fatalf("the shipped approval table has a row for %s before any entry is supported", id)
	}
}

func TestRenderRefusesTemplateBindingsUntilARendererExists(t *testing.T) {
	withApprovalRow(t, "claude", "x")
	in := testInput(t)
	cp := *in.Entry
	cp.Gateway.BaseURL = harnessregistry.Binding{Kind: harnessregistry.BindingTemplate, Name: "opencode_provider_json", Slot: "baseURL"}
	in.Entry = &cp
	// The hand-built entry fails registry validation first (claude has no
	// template rows); either refusal is a refusal, never a render.
	if _, r := Render(in); r == nil {
		t.Fatal("a template-bound entry rendered")
	}
	if r := CheckRenderable(&cp); r == nil {
		t.Fatal("CheckRenderable accepted a template binding")
	}
}

func TestRenderRevalidatesAHandBuiltEntry(t *testing.T) {
	withApprovalRow(t, "claude", "x")
	in := testInput(t)
	cp := *in.Entry
	cp.Gateway = in.Entry.Gateway
	cp.Gateway.BaseURL = harnessregistry.Binding{Kind: harnessregistry.BindingEnv, Name: "HTTPS_PROXY"}
	in.Entry = &cp
	if _, r := Render(in); r == nil || r.Reason != ReasonRegistryInvalid {
		t.Fatalf("a variable outside the allowlist rendered: %v", r)
	}
}

func TestRenderRefusesDuplicateVariable(t *testing.T) {
	withApprovalRow(t, "claude", "x")
	in := testInput(t)
	cp := *in.Entry
	cp.Gateway.Models = append([]harnessregistry.ModelBind(nil), in.Entry.Gateway.Models...)
	cp.Gateway.Models[1].Binding = cp.Gateway.Models[0].Binding
	// Two roles on one variable would let the later pin silently win; the entry
	// is still a valid registry shape (roles differ), so the renderer refuses.
	in.Entry = &cp
	if _, r := Render(in); r == nil {
		t.Fatal("duplicate variable rendered")
	}
}
