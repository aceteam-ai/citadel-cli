package cmd

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// stepTestClock advances one millisecond per reading, so every step has a
// nonzero, deterministic duration.
func stepTestClock() func() time.Time {
	t := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return func() time.Time {
		t = t.Add(time.Millisecond)
		return t
	}
}

// verifyStepsBinding is the verifier recipe from docs/run-job-template-contract.md:
// recompute the step hash from the reported steps, rebuild the signed payload
// from the binding and the receipt, and check the node signature.
func verifyStepsBinding(pub *ecdsa.PublicKey, steps []worker.TemplateStep, receipt, binding map[string]any) error {
	stepsSHA, err := templateStepsSHA256(steps)
	if err != nil {
		return err
	}
	if binding["steps_sha256"] != stepsSHA {
		return errors.New("steps_sha256 does not match the reported steps")
	}
	if binding["receipt_signature"] != receipt["signature"] {
		return errors.New("binding names another receipt")
	}
	payload, err := templateStepsBindingPayload(receipt["job_id"].(string), receipt["node_id"].(string), stepsSHA, receipt["output_sha256"].(string), receipt["signature"].(string))
	if err != nil {
		return err
	}
	msg, err := nodeidentity.ContextMessage(templateStepsBindingContext, payload)
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(binding["signature"].(string))
	if err != nil {
		return err
	}
	d := sha256.Sum256(msg)
	if !ecdsa.VerifyASN1(pub, d[:], sig) {
		return errors.New("bad signature")
	}
	return nil
}

func cloneSteps(steps []worker.TemplateStep) []worker.TemplateStep {
	out := make([]worker.TemplateStep, len(steps))
	for i, s := range steps {
		s.Params = map[string]any{}
		for k, v := range steps[i].Params {
			s.Params[k] = v
		}
		out[i] = s
	}
	return out
}

func TestLiveTemplateRunOps_EmitsStepLogAndSignedStepsBinding(t *testing.T) {
	t.Setenv("CITADEL_SIGN_AEP_RECEIPTS", "1")
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "scene.json"), []byte(`{"scene":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	registerTestBuiltin(t, "test-steps-render", func(_ context.Context, _ json.RawMessage, _ []string, outDir string) ([]string, error) {
		return []string{"render.mp4"}, os.WriteFile(filepath.Join(outDir, "render.mp4"), []byte("frames"), 0o600)
	})
	req := verifiedTemplateRequest(t, worker.TemplateRunRequest{
		JobID: "job-steps", TemplateKey: "steps-render",
		Runner:     json.RawMessage(`{"kind":"builtin","handler":"test-steps-render"}`),
		InputFiles: boundTemplateInputJSON(t, []map[string]any{{"path": "node:n1/scene.json", "node_id": "n1", "node_path": "scene.json"}}),
	})
	signer := newAEPTestSigner(t)
	ops := liveTemplateRunOps{workspaceDir: ws, nodeID: "n1", receiptSigner: signer, receiptNodeID: func() string { return "serving-node" }, now: stepTestClock()}
	res, err := ops.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := []string{templateStepValidate, templateStepStageInputs, templateStepRunnerLaunch, templateStepVerifyInputs, templateStepWriteOutputs, templateStepSignReceipt}
	if len(res.Steps) != len(want) {
		t.Fatalf("steps = %+v, want names %v", res.Steps, want)
	}
	resolvedWS, _ := filepath.EvalSymlinks(ws)
	for i, s := range res.Steps {
		if s.Name != want[i] || s.Status != templateStepStatusOK {
			t.Fatalf("step %d = %+v, want %s ok", i, s, want[i])
		}
		started, err1 := time.Parse(time.RFC3339Nano, s.StartedAt)
		ended, err2 := time.Parse(time.RFC3339Nano, s.EndedAt)
		if err1 != nil || err2 != nil || !ended.After(started) {
			t.Fatalf("step %s has no positive timing: %q..%q", s.Name, s.StartedAt, s.EndedAt)
		}
		for k, v := range s.Params {
			if str, ok := v.(string); ok && (strings.Contains(str, ws) || strings.Contains(str, resolvedWS)) {
				t.Fatalf("step %s param %s leaks the absolute workspace path: %q", s.Name, k, str)
			}
		}
	}
	if got := res.Steps[2].Params["handler"]; got != "test-steps-render" {
		t.Fatalf("runner_launch handler = %v", got)
	}
	if got := res.Steps[4].Params["paths"]; got != "render.mp4" {
		t.Fatalf("write_outputs paths = %v", got)
	}
	again, err := templateStepsSHA256(res.Steps)
	if err != nil || again != res.StepsSHA256 || !strings.HasPrefix(again, "sha256:") {
		t.Fatalf("step hash not stable: reported %q recomputed %q err %v", res.StepsSHA256, again, err)
	}
	if res.NodeVersion != Version || res.NodeVersion == "" {
		t.Fatalf("node_version = %q, want %q", res.NodeVersion, Version)
	}
	if res.Receipt == nil || res.StepsBinding == nil {
		t.Fatalf("receipt %v binding %v", res.Receipt, res.StepsBinding)
	}
	if err := verifyStepsBinding(&signer.key.PublicKey, res.Steps, res.Receipt, res.StepsBinding); err != nil {
		t.Fatalf("binding does not verify: %v", err)
	}

	// A removed step or a changed parameter invalidates the signed binding.
	removed := cloneSteps(res.Steps)
	removed = append(removed[:3], removed[4:]...)
	if err := verifyStepsBinding(&signer.key.PublicKey, removed, res.Receipt, res.StepsBinding); err == nil {
		t.Fatal("binding verified after a step was removed")
	}
	changed := cloneSteps(res.Steps)
	changed[2].Params["handler"] = "other-builtin"
	if err := verifyStepsBinding(&signer.key.PublicKey, changed, res.Receipt, res.StepsBinding); err == nil {
		t.Fatal("binding verified after a parameter changed")
	}
	forged := map[string]any{}
	for k, v := range res.StepsBinding {
		forged[k] = v
	}
	forgedSHA, _ := templateStepsSHA256(changed)
	forged["steps_sha256"] = forgedSHA
	if err := verifyStepsBinding(&signer.key.PublicKey, changed, res.Receipt, forged); err == nil {
		t.Fatal("binding verified with a substituted step hash")
	}

	// The worker result carries the telemetry keys the platform reads.
	out := map[string]any{}
	raw, _ := json.Marshal(res)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"steps", "steps_sha256", "steps_binding", "node_version", "duration_ms"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("result missing %q: %s", k, raw)
		}
	}
}

func TestLiveTemplateRunOps_UnsignedRunStillReportsStepHash(t *testing.T) {
	t.Setenv("CITADEL_SIGN_AEP_RECEIPTS", "")
	ws := t.TempDir()
	registerTestBuiltin(t, "test-steps-unsigned", func(_ context.Context, _ json.RawMessage, _ []string, outDir string) ([]string, error) {
		return []string{"a.txt"}, os.WriteFile(filepath.Join(outDir, "a.txt"), []byte("a"), 0o600)
	})
	req := verifiedTemplateRequest(t, worker.TemplateRunRequest{
		JobID: "job-unsigned", TemplateKey: "steps-unsigned",
		Runner: json.RawMessage(`{"kind":"builtin","handler":"test-steps-unsigned"}`),
	})
	res, err := (liveTemplateRunOps{workspaceDir: ws, nodeID: "n1", now: stepTestClock()}).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Receipt != nil || res.StepsBinding != nil {
		t.Fatalf("unsigned run produced receipt %v binding %v", res.Receipt, res.StepsBinding)
	}
	if len(res.Steps) != 5 || res.Steps[4].Name != templateStepWriteOutputs || res.StepsSHA256 == "" {
		t.Fatalf("steps %+v hash %q", res.Steps, res.StepsSHA256)
	}
}

func TestLiveTemplateRunOps_FailingBuiltinReturnsFailedStepAndBoundedTail(t *testing.T) {
	ws := t.TempDir()
	resolvedWS, _ := filepath.EvalSymlinks(ws)
	registerTestBuiltin(t, "test-steps-fail", func(_ context.Context, _ json.RawMessage, _ []string, outDir string) ([]string, error) {
		noise := strings.Repeat("frame dropped\n", 400)
		return nil, errors.New(noise + "ffmpeg failed writing " + filepath.Join(outDir, "x.mp4") + " api_key=supersecretvalue123")
	})
	req := verifiedTemplateRequest(t, worker.TemplateRunRequest{
		JobID: "job-fail", TemplateKey: "steps-fail",
		Runner: json.RawMessage(`{"kind":"builtin","handler":"test-steps-fail"}`),
	})
	res, err := (liveTemplateRunOps{workspaceDir: ws, nodeID: "n1", now: stepTestClock()}).Run(context.Background(), req)
	if res != nil || err == nil {
		t.Fatalf("res %v err %v", res, err)
	}
	var runErr *worker.TemplateRunError
	if !errors.As(err, &runErr) {
		t.Fatalf("error %T is not a TemplateRunError", err)
	}
	last := runErr.Steps[len(runErr.Steps)-1]
	if last.Name != templateStepRunnerLaunch || last.Status != templateStepStatusFailed || last.EndedAt == "" {
		t.Fatalf("last step = %+v, want failed runner_launch", last)
	}
	for _, s := range runErr.Steps[:len(runErr.Steps)-1] {
		if s.Status != templateStepStatusOK {
			t.Fatalf("earlier step %+v not ok", s)
		}
	}
	tail := runErr.StderrTail
	if len(tail) == 0 || len(tail) > templateMaxStderrTail {
		t.Fatalf("stderr_tail length %d, want 1..%d", len(tail), templateMaxStderrTail)
	}
	if !strings.Contains(tail, "ffmpeg failed writing") || strings.Contains(tail, "supersecretvalue123") {
		t.Fatalf("stderr_tail not bounded to the tail or not scrubbed: %q", tail)
	}
	if strings.Contains(tail, ws) || strings.Contains(tail, resolvedWS) {
		t.Fatalf("stderr_tail leaks the absolute workspace path: %q", tail)
	}
	if sha, _ := templateStepsSHA256(runErr.Steps); sha != runErr.StepsSHA256 {
		t.Fatalf("failure step hash %q, recomputed %q", runErr.StepsSHA256, sha)
	}
	if runErr.NodeVersion != Version {
		t.Fatalf("node_version %q", runErr.NodeVersion)
	}
}

func TestTemplateStepLog_BoundsStepsAndParams(t *testing.T) {
	l := newTemplateStepLog(stepTestClock())
	l.begin("filter", map[string]any{"float": 1.5, "nested": map[string]any{"a": 1}, "long": strings.Repeat("x", 1000), "token": "password=hunter2hunter2", "n": 3, "ok": true})
	l.end(templateStepStatusOK)
	p := l.snapshot()[0].Params
	if _, ok := p["float"]; ok {
		t.Fatal("float param kept")
	}
	if _, ok := p["nested"]; ok {
		t.Fatal("nested param kept")
	}
	if s := p["long"].(string); len(s) != templateMaxStepParamString {
		t.Fatalf("long param length %d", len(s))
	}
	if s := p["token"].(string); strings.Contains(s, "hunter2") {
		t.Fatalf("credential not scrubbed: %q", s)
	}
	if p["n"] != int64(3) || p["ok"] != true {
		t.Fatalf("scalar params lost: %v", p)
	}

	l = newTemplateStepLog(stepTestClock())
	big := map[string]any{}
	for i := 0; i < 40; i++ {
		big["k"+strings.Repeat("i", i)] = int64(i)
	}
	for i := 0; i < templateMaxSteps+5; i++ {
		l.begin("step", big)
	}
	l.end(templateStepStatusOK)
	steps := l.snapshot()
	if len(steps) != templateMaxSteps {
		t.Fatalf("recorded %d steps, want %d", len(steps), templateMaxSteps)
	}
	if n := len(steps[0].Params); n != templateMaxStepParams {
		t.Fatalf("%d params, want %d", n, templateMaxStepParams)
	}
}
