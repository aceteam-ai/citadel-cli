// cmd/run_job_template_steps.go
//
// RUN_JOB_TEMPLATE execution telemetry (citadel-cli#1445): the bounded step log
// liveTemplateRunOps.Run records, its canonical hash, the node-signed binding
// of that hash to the run's receipt, and the scrubbed failure tail.
package cmd

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/aep"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/redact"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// Stable step names. The platform keys its run page on these strings.
const (
	templateStepValidate       = "validate"
	templateStepStageInputs    = "stage_inputs"
	templateStepRunnerLaunch   = "runner_launch"
	templateStepVerifyInputs   = "verify_inputs"
	templateStepWriteOutputs   = "write_outputs"
	templateStepSignReceipt    = "sign_receipt"
	templateStepStatusOK       = "ok"
	templateStepStatusFailed   = "failed"
	templateMaxSteps           = 32
	templateMaxStepParams      = 16
	templateMaxStepParamString = 256
	templateMaxStderrTail      = 2048

	// templateStepsBindingContext is the signing context of the steps binding:
	// the node signs nodeidentity.ContextMessage(context, canonical payload).
	templateStepsBindingContext = "citadel/run-job-template-steps/v1"
)

// templateStepLog records the steps of one run. It is not safe for concurrent
// use; one Run owns it.
type templateStepLog struct {
	now   func() time.Time
	steps []worker.TemplateStep
	open  int
	scrub func(string) string
}

func newTemplateStepLog(now func() time.Time) *templateStepLog {
	if now == nil {
		now = time.Now
	}
	return &templateStepLog{now: now, open: -1, scrub: func(s string) string { return s }}
}

func templateStepTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// begin closes any open step as ok and opens name. Past templateMaxSteps the
// step is not recorded.
func (l *templateStepLog) begin(name string, params map[string]any) {
	l.end(templateStepStatusOK)
	if len(l.steps) >= templateMaxSteps {
		return
	}
	l.steps = append(l.steps, worker.TemplateStep{
		Name:      name,
		StartedAt: templateStepTime(l.now()),
		Status:    "running",
		Params:    l.boundParams(params),
	})
	l.open = len(l.steps) - 1
}

// set adds or replaces one parameter on the open step.
func (l *templateStepLog) set(key string, value any) {
	if l.open < 0 {
		return
	}
	p := l.steps[l.open].Params
	if _, exists := p[key]; !exists && len(p) >= templateMaxStepParams {
		return
	}
	if v, ok := l.boundValue(value); ok {
		p[key] = v
	}
}

func (l *templateStepLog) end(status string) {
	if l.open < 0 {
		return
	}
	l.steps[l.open].EndedAt = templateStepTime(l.now())
	l.steps[l.open].Status = status
	l.open = -1
}

// snapshot closes nothing and returns a copy of the closed steps.
func (l *templateStepLog) snapshot() []worker.TemplateStep {
	out := make([]worker.TemplateStep, len(l.steps))
	copy(out, l.steps)
	return out
}

func (l *templateStepLog) boundParams(params map[string]any) map[string]any {
	out := make(map[string]any, len(params))
	for k, v := range params {
		if len(out) >= templateMaxStepParams {
			break
		}
		if bv, ok := l.boundValue(v); ok {
			out[k] = bv
		}
	}
	return out
}

// boundValue keeps strings (scrubbed and truncated), integers and booleans.
// Anything else is dropped so the canonical hash never depends on float
// rendering or nested structure.
func (l *templateStepLog) boundValue(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		s := redact.Text(l.scrub(x))
		if len(s) > templateMaxStepParamString {
			s = strings.ToValidUTF8(s[:templateMaxStepParamString], "")
		}
		return s, true
	case bool:
		return x, true
	case int:
		return int64(x), true
	case int64:
		return x, true
	default:
		return nil, false
	}
}

// templateStepsSHA256 is the canonical hash of a step log: Python
// json.dumps({"steps": steps}, sort_keys=True, separators=(",", ":")),
// sha256, "sha256:<hex>". A verifier recomputes it from the reported steps.
func templateStepsSHA256(steps []worker.TemplateStep) (string, error) {
	if steps == nil {
		steps = []worker.TemplateStep{}
	}
	return canonicalJSONSHA256(map[string]any{"steps": steps})
}

// templateStepsBindingPayload is the canonical byte string the node signs for
// a steps binding. It names the job and node, the step hash, and the receipt's
// own signature, so a binding cannot be moved onto another receipt.
func templateStepsBindingPayload(jobID, nodeID, stepsSHA, outputSHA, receiptSignature string) ([]byte, error) {
	raw, err := json.Marshal(map[string]string{
		"job_id":            jobID,
		"node_id":           nodeID,
		"output_sha256":     outputSHA,
		"receipt_signature": receiptSignature,
		"steps_sha256":      stepsSHA,
	})
	if err != nil {
		return nil, err
	}
	return jobs.NormalizeTemplateParams(raw)
}

// signTemplateStepsBinding signs the step hash into an object tied to receipt.
// It returns an error when receipt carries no signature or signing fails.
func signTemplateStepsBinding(signer aep.Signer, receipt map[string]any, stepsSHA string) (map[string]any, error) {
	if signer == nil || receipt == nil {
		return nil, errors.New("no signed receipt to bind")
	}
	str := func(k string) string { s, _ := receipt[k].(string); return s }
	sig, jobID, nodeID, outputSHA := str("signature"), str("job_id"), str("node_id"), str("output_sha256")
	if sig == "" || jobID == "" || nodeID == "" {
		return nil, errors.New("receipt is not signed")
	}
	payload, err := templateStepsBindingPayload(jobID, nodeID, stepsSHA, outputSHA, sig)
	if err != nil {
		return nil, err
	}
	msg, err := nodeidentity.ContextMessage(templateStepsBindingContext, payload)
	if err != nil {
		return nil, err
	}
	bsig, err := signer.Sign(msg)
	if err != nil {
		return nil, fmt.Errorf("sign steps binding: %w", err)
	}
	fp, err := signer.PublicKeyFingerprint()
	if err != nil {
		return nil, fmt.Errorf("steps binding fingerprint: %w", err)
	}
	return map[string]any{
		"context":                templateStepsBindingContext,
		"job_id":                 jobID,
		"node_id":                nodeID,
		"output_sha256":          outputSHA,
		"receipt_signature":      sig,
		"steps_sha256":           stepsSHA,
		"public_key_fingerprint": fp,
		"signature":              base64.StdEncoding.EncodeToString(bsig),
	}, nil
}

// templateNodeCommit is the VCS revision the running binary was built from, or
// "" when the build carried none.
var templateNodeCommit = sync.OnceValue(func() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev != "" && dirty {
		rev += "-dirty"
	}
	return rev
})

// templateWorkspaceScrubber replaces the absolute workspace path with "." so
// step params and failure text name paths relative to the job workspace.
func templateWorkspaceScrubber(workspaceDir string) func(string) string {
	if workspaceDir == "" {
		return func(s string) string { return s }
	}
	prefix := filepath.Clean(workspaceDir)
	return func(s string) string {
		s = strings.ReplaceAll(s, prefix+string(filepath.Separator), "")
		return strings.ReplaceAll(s, prefix, ".")
	}
}

// templateStderrTail is the bounded, scrubbed tail of a failure's text.
func templateStderrTail(err error, scrub func(string) string) string {
	if err == nil {
		return ""
	}
	s := strings.TrimSpace(err.Error())
	if scrub != nil {
		s = scrub(s)
	}
	s = redact.Text(s)
	if len(s) > templateMaxStderrTail {
		s = strings.ToValidUTF8(s[len(s)-templateMaxStderrTail:], "")
	}
	return s
}
