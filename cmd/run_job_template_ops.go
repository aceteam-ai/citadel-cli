// cmd/run_job_template_ops.go
//
// cmd-side live adapter for the RUN_JOB_TEMPLATE worker handler (citadel-cli#1149,
// aceteam#10288). The worker handler enforces the security invariants (per-node
// stream gate, manifest-hash recompute, builtin-only kind); this adapter does the
// side effects the worker package must not import: dispatch to a compiled-in
// builtin, write outputs under the node workspace, hash inputs/outputs, and sign
// the AEP receipt with the node key. Same seam shape as liveAppOps / liveExposeOps.
//
// Production builtins register through the exported
// RegisterBuiltinTemplateRunner seam from their own files, not here.
package cmd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/aep"
	"github.com/aceteam-ai/citadel-cli/internal/artifact"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// BuiltinTemplateRunner is a compiled-in template handler. It receives the
// template's params, the on-disk absolute paths of per-run staged input
// snapshots, and an absolute per-run output directory (already inside the node
// workspace), and returns the paths of the outputs it wrote, RELATIVE to outDir.
// It must write only under outDir; the caller opens every returned path through
// an os.Root anchored at that exact directory.
type BuiltinTemplateRunner func(ctx context.Context, params json.RawMessage, inputs []string, outDir string) (outputRelPaths []string, err error)

// templateRunBinding is the node-trusted identity of one RUN_JOB_TEMPLATE run.
// Every field comes from local configuration or the job envelope (the job id
// and the exact per-node source queue), never from template params.
type templateRunBinding struct {
	JobID           string
	NodeID          string
	OrgID           string
	TemplateKey     string
	TemplateVersion int
	// ContentHash is the approved manifest hash the worker already recomputed,
	// normalized to "sha256:<hex>".
	ContentHash string
}

// attestedTemplateResult is what an attested builtin returns. Binding is hashed
// (Python-compatible canonical JSON) into the signed receipt's input_sha256, so
// it must name every identity the run is bound to. Report and Usage are bounded
// by the builtin and returned inline.
type attestedTemplateResult struct {
	Outputs []string
	Binding any
	Report  map[string]any
	Usage   map[string]any
}

// attestedTemplateRunner is a compiled-in builtin whose run is bound to the
// node, job and organization and whose result must carry a signed receipt.
// liveTemplateRunOps preflights the signer before calling it and fails the run
// rather than return an unsigned result.
type attestedTemplateRunner func(ctx context.Context, bind templateRunBinding, params json.RawMessage, inputs []string, outDir string) (*attestedTemplateResult, error)

// registeredTemplateBuiltin holds exactly one of the two builtin shapes.
type registeredTemplateBuiltin struct {
	plain    BuiltinTemplateRunner
	attested attestedTemplateRunner
}

var (
	builtinTemplateRunnersMu sync.RWMutex
	builtinTemplateRunners   = map[string]registeredTemplateBuiltin{}
)

// RegisterBuiltinTemplateRunner registers a compiled-in builtin under the name a
// template's runner.handler references. Real builtins (audio-mix,
// papercraft-render) register themselves from their own files.
func RegisterBuiltinTemplateRunner(name string, fn BuiltinTemplateRunner) {
	builtinTemplateRunnersMu.Lock()
	defer builtinTemplateRunnersMu.Unlock()
	builtinTemplateRunners[name] = registeredTemplateBuiltin{plain: fn}
}

// registerAttestedTemplateRunner registers a builtin that requires a signed,
// identity-bound receipt (local-flow-run).
func registerAttestedTemplateRunner(name string, fn attestedTemplateRunner) {
	builtinTemplateRunnersMu.Lock()
	defer builtinTemplateRunnersMu.Unlock()
	builtinTemplateRunners[name] = registeredTemplateBuiltin{attested: fn}
}

func lookupBuiltinTemplateRunner(name string) (registeredTemplateBuiltin, bool) {
	builtinTemplateRunnersMu.RLock()
	defer builtinTemplateRunnersMu.RUnlock()
	entry, ok := builtinTemplateRunners[name]
	if ok && entry.plain == nil && entry.attested == nil {
		ok = false
	}
	return entry, ok
}

// errTemplateBuiltinRefused marks a builtin the running profile does not allow.
// It is terminal: a retry on the same node cannot change the profile.
var errTemplateBuiltinRefused = errors.New("run_job_template: builtin not available in this profile")

// liveTemplateRunOps implements worker.TemplateRunOps against the node workspace
// and the compiled-in builtin registry.
type liveTemplateRunOps struct {
	workspaceDir string
	nodeID       string
	// builtinPolicy, when non-nil, restricts which compiled-in builtins this
	// instance may run. It returns "" to allow a builtin, else the refusal
	// reason. nil (the ordinary node) allows every registered builtin. The HPC
	// profile sets it so builtins that need a local listener are refused.
	builtinPolicy func(handler string) string
	// Per-instance seam for deterministic mutation during output hashing.
	hashOutput func(context.Context, *os.File, int64) (string, int64, error)
	// receiptSigner signs attested builtin receipts. nil uses the convergent
	// node identity, the same key the CSR path registers.
	receiptSigner aep.Signer
	// receiptNodeID returns the serving node id this worker publishes (the
	// published node name, or the enrolled node id on the HPC profile). nil falls
	// back to the signer's key fingerprint in aep.ResolveNodeID.
	receiptNodeID func() string
	// now stamps step-log times (citadel-cli#1445). nil is time.Now.
	now func() time.Time
}

// receiptNodeIDValue returns the serving node id to sign into a receipt.
func (o liveTemplateRunOps) receiptNodeIDValue() string {
	if o.receiptNodeID != nil {
		return o.receiptNodeID()
	}
	return ""
}

const (
	// These are code-owned execution-policy limits, not feature flags. The input
	// ceiling permits sizable media assets without allowing one delivery to stage
	// an unbounded snapshot. The output ceiling accommodates the two hour-scale
	// videos or one PCM mix produced by today's approved builtins.
	templateMaxInputBytes    int64 = 4 << 30
	templateMaxOutputFiles         = 16
	templateMaxOutputEntries       = 64
	templateMaxOutputBytes   int64 = 8 << 30

	// Lazy node:path consumers need successful outputs after the job completes.
	// Seven days covers delayed collection/retry without making artifacts
	// permanent. A sweep runs before each template attempt.
	templateOutputRetention = 7 * 24 * time.Hour
	templateCompleteMarker  = ".citadel-complete-v1"
	templateCompleteBody    = "complete\n"
)

var templateGCMu sync.Mutex

// Run dispatches an already-verified template request to its builtin, collects
// the outputs as node-backed references, and (when enabled) attaches a signed
// receipt. The worker handler has already checked the per-node gate, the manifest
// hash, and that the runner is a builtin with a non-empty handler name.
//
// Every run records a step log (citadel-cli#1445). A failure returns a
// *worker.TemplateRunError that wraps the original error and carries the log
// up to the failed step plus a scrubbed tail of the failure text.
func (o liveTemplateRunOps) Run(ctx context.Context, req worker.TemplateRunRequest) (*worker.TemplateRunResult, error) {
	start := time.Now()
	steps := newTemplateStepLog(o.now)
	res, err := o.run(ctx, req, steps, start)
	if err == nil {
		return res, nil
	}
	steps.end(templateStepStatusFailed)
	logged := steps.snapshot()
	stepsSHA, _ := templateStepsSHA256(logged)
	return nil, &worker.TemplateRunError{
		Err:         err,
		Steps:       logged,
		StepsSHA256: stepsSHA,
		DurationMs:  time.Since(start).Milliseconds(),
		NodeVersion: Version,
		NodeCommit:  templateNodeCommit(),
		StderrTail:  templateStderrTail(err, steps.scrub),
	}
}

func (o liveTemplateRunOps) run(ctx context.Context, req worker.TemplateRunRequest, steps *templateStepLog, start time.Time) (*worker.TemplateRunResult, error) {
	steps.begin(templateStepValidate, map[string]any{
		"template_key":     req.TemplateKey,
		"template_version": int64(req.TemplateVersion),
	})
	if strings.TrimSpace(o.workspaceDir) == "" {
		return nil, fmt.Errorf("workspace directory is not configured")
	}

	runner, err := worker.ValidateTemplateRunRequest(req, o.nodeID)
	if err != nil {
		return nil, err
	}
	req.Params, err = jobs.NormalizeTemplateParams(req.Params)
	if err != nil {
		return nil, err
	}
	if o.builtinPolicy != nil {
		if reason := o.builtinPolicy(runner.Handler); reason != "" {
			return nil, fmt.Errorf("%w: %q: %s", errTemplateBuiltinRefused, runner.Handler, reason)
		}
	}
	entry, ok := lookupBuiltinTemplateRunner(runner.Handler)
	if !ok {
		return nil, fmt.Errorf("%w: %q", worker.ErrTemplateUnknownHandler, runner.Handler)
	}
	var signer aep.Signer
	if entry.attested != nil {
		// Dispatched attested work fails closed before anything runs when it
		// could not sign its receipt (jobs.ErrReceiptSigningUnavailable).
		signer = o.attestedSigner()
		if err := (jobs.WorkReceiptConfig{Signer: signer, Dispatched: true}).Preflight(); err != nil {
			return nil, err
		}
		if req.OrgID == "" {
			return nil, fmt.Errorf("builtin %q refused: the job did not arrive on this node's organization stream", runner.Handler)
		}
	}
	inputFiles, err := jobs.ParseTemplateInputFiles(req.InputFiles, o.nodeID)
	if err != nil {
		return nil, err
	}

	workspaceDir, err := filepath.Abs(o.workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace: %w", err)
	}
	workspaceDir, err = filepath.EvalSymlinks(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace symlinks: %w", err)
	}
	steps.scrub = templateWorkspaceScrubber(workspaceDir)
	workspaceRoot, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer workspaceRoot.Close()
	if err := pruneRetainedTemplateAttempts(workspaceRoot, time.Now(), templateOutputRetention); err != nil {
		return nil, fmt.Errorf("prune retained template outputs: %w", err)
	}

	// Each delivery attempt owns a unique namespace. executeWithDeadline can
	// abandon a handler that has not observed cancellation yet; a later retry
	// must never remove or reuse paths the old goroutine may still be touching.
	attempt, err := newTemplateAttemptSegment()
	if err != nil {
		return nil, err
	}
	relRun := filepath.Join("templates", sanitizeTemplateSegment(req.TemplateKey), sanitizeTemplateSegment(req.JobID), attempt)
	relInputs := filepath.Join(relRun, "inputs")
	relOut := filepath.Join(relRun, "out")
	steps.set("handler", runner.Handler)
	steps.set("attested", entry.attested != nil)
	steps.begin(templateStepStageInputs, map[string]any{
		"inputs":    int64(len(inputFiles)),
		"input_dir": filepath.ToSlash(relInputs),
	})
	if err := workspaceRoot.MkdirAll(relInputs, 0o700); err != nil {
		return nil, errors.Join(fmt.Errorf("create input staging directory: %w", err), removeTemplateAttempt(workspaceRoot, relRun))
	}
	if err := workspaceRoot.MkdirAll(relOut, 0o755); err != nil {
		return nil, errors.Join(fmt.Errorf("create output directory: %w", err), removeTemplateAttempt(workspaceRoot, relRun))
	}
	inputRoot, err := workspaceRoot.OpenRoot(relInputs)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open input staging root: %w", err), removeTemplateAttempt(workspaceRoot, relRun))
	}
	inputs, inputRels, inputHashes, err := o.resolveInputs(ctx, inputFiles, workspaceRoot, inputRoot, filepath.Join(workspaceRoot.Name(), relInputs), templateMaxInputBytes)
	if err != nil {
		return nil, errors.Join(err, cleanupTemplateAttempt(workspaceRoot, inputRoot, nil, relRun))
	}
	outRoot, err := workspaceRoot.OpenRoot(relOut)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open output root: %w", err), cleanupTemplateAttempt(workspaceRoot, inputRoot, nil, relRun))
	}

	steps.begin(templateStepRunnerLaunch, map[string]any{
		"handler":    runner.Handler,
		"attested":   entry.attested != nil,
		"output_dir": filepath.ToSlash(relOut),
	})
	var outRels []string
	var attested *attestedTemplateResult
	var runErr error
	if entry.attested != nil {
		attested, runErr = entry.attested(ctx, templateRunBinding{
			JobID:           req.JobID,
			NodeID:          o.nodeID,
			OrgID:           req.OrgID,
			TemplateKey:     req.TemplateKey,
			TemplateVersion: req.TemplateVersion,
			ContentHash:     "sha256:" + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(req.ContentHash)), "sha256:"),
		}, req.Params, inputs, filepath.Join(workspaceRoot.Name(), relOut))
		if runErr == nil && attested == nil {
			runErr = fmt.Errorf("attested builtin returned no result")
		}
		if runErr == nil {
			outRels = attested.Outputs
		}
	} else {
		outRels, runErr = entry.plain(ctx, req.Params, inputs, filepath.Join(workspaceRoot.Name(), relOut))
	}
	if runErr != nil {
		return nil, errors.Join(fmt.Errorf("builtin %q: %w", runner.Handler, runErr), cleanupTemplateAttempt(workspaceRoot, inputRoot, outRoot, relRun))
	}
	steps.begin(templateStepVerifyInputs, map[string]any{"inputs": int64(len(inputRels))})
	if err := verifyStagedTemplateInputs(ctx, inputRoot, inputRels, inputHashes); err != nil {
		return nil, errors.Join(err, cleanupTemplateAttempt(workspaceRoot, inputRoot, outRoot, relRun))
	}

	steps.begin(templateStepWriteOutputs, map[string]any{
		"outputs":    int64(len(outRels)),
		"output_dir": filepath.ToSlash(relOut),
	})
	maxFiles, maxEntries := templateMaxOutputFiles, templateMaxOutputEntries
	if runner.Handler == videoFramesBuiltinName {
		maxFiles, maxEntries = videoFramesMaxOutputs, videoFramesMaxOutputs
	}
	outputs, outputDigests, err := o.collectOutputs(ctx, outRoot, relOut, outRels, maxFiles, maxEntries, templateMaxOutputBytes)
	if err != nil {
		return nil, errors.Join(err, cleanupTemplateAttempt(workspaceRoot, inputRoot, outRoot, relRun))
	}
	var totalBytes int64
	for _, out := range outputs {
		totalBytes += out.Bytes
	}
	steps.set("bytes", totalBytes)
	steps.set("paths", strings.Join(outRels, ","))

	res := &worker.TemplateRunResult{
		Outputs:     outputs,
		InputHashes: inputHashes,
		NodeVersion: Version,
		NodeCommit:  templateNodeCommit(),
	}
	if attested != nil {
		// Sign before the attempt is marked complete, so a signing failure
		// leaves no retained output that could be read without a receipt.
		steps.begin(templateStepSignReceipt, map[string]any{"attested": true})
		attestedReceipt, attestedUsage, err := o.signAttestedReceipt(signer, req, attested, outputDigests)
		if err != nil {
			return nil, errors.Join(err, cleanupTemplateAttempt(workspaceRoot, inputRoot, outRoot, relRun))
		}
		steps.end(templateStepStatusOK)
		if err := o.attachSteps(res, steps, signer, attestedReceipt); err != nil {
			// The binding is part of the attested contract: fail closed.
			return nil, errors.Join(jobs.ErrReceiptSigningUnavailable, cleanupTemplateAttempt(workspaceRoot, inputRoot, outRoot, relRun))
		}
		if err := finishTemplateAttempt(workspaceRoot, inputRoot, outRoot, relRun, relInputs); err != nil {
			return nil, err
		}
		res.Receipt = attestedReceipt
		res.AEPReceipt = attestedReceipt
		res.WorkReceipts = []map[string]any{attestedReceipt}
		res.Usage = attestedUsage
		res.Report = attested.Report
		res.DurationMs = time.Since(start).Milliseconds()
		return res, nil
	}
	if err := finishTemplateAttempt(workspaceRoot, inputRoot, outRoot, relRun, relInputs); err != nil {
		return nil, err
	}
	var receiptSigner aep.Signer
	if update.IsTruthy(os.Getenv("CITADEL_SIGN_AEP_RECEIPTS")) {
		steps.begin(templateStepSignReceipt, map[string]any{"attested": false})
		receiptSigner = o.attestedSigner()
		res.Receipt = signRunJobTemplateReceiptWith(receiptSigner, req, outputDigests, o.receiptNodeIDValue())
		steps.set("signed", res.Receipt != nil)
	}
	steps.end(templateStepStatusOK)
	if err := o.attachSteps(res, steps, receiptSigner, res.Receipt); err != nil {
		// Fail open like the generic receipt: the run succeeded.
		Log("template %q: steps binding not signed: %v", req.TemplateKey, err)
	}
	res.DurationMs = time.Since(start).Milliseconds()
	return res, nil
}

// attachSteps puts the closed step log and its hash on res and, when receipt
// is non-nil, the node-signed binding of that hash to receipt. The log is
// attached even when the binding fails.
func (o liveTemplateRunOps) attachSteps(res *worker.TemplateRunResult, steps *templateStepLog, signer aep.Signer, receipt map[string]any) error {
	res.Steps = steps.snapshot()
	stepsSHA, err := templateStepsSHA256(res.Steps)
	if err != nil {
		return fmt.Errorf("hash steps: %w", err)
	}
	res.StepsSHA256 = stepsSHA
	if receipt == nil {
		return nil
	}
	binding, err := signTemplateStepsBinding(signer, receipt, stepsSHA)
	if err != nil {
		return err
	}
	res.StepsBinding = binding
	return nil
}

func (o liveTemplateRunOps) attestedSigner() aep.Signer {
	if o.receiptSigner != nil {
		return o.receiptSigner
	}
	return nodeidentity.Convergent(network.GetNodeConfigDir())
}

// signAttestedReceipt signs the run_job_template receipt for an attested
// builtin. Unlike signRunJobTemplateReceipt it is not gated on an environment
// flag and never fails open: any error is jobs.ErrReceiptSigningUnavailable.
// input_sha256 is the hash of the builtin's binding manifest (Python-compatible
// canonical JSON), so the receipt binds node, job, organization, template and
// whatever the builtin adds; output_sha256 hashes the ordered output digests
// exactly as the generic template receipt does.
func (o liveTemplateRunOps) signAttestedReceipt(signer aep.Signer, req worker.TemplateRunRequest, attested *attestedTemplateResult, outputDigests []string) (map[string]any, map[string]any, error) {
	bindingSHA, err := canonicalJSONSHA256(attested.Binding)
	if err != nil {
		return nil, nil, fmt.Errorf("hash receipt binding: %w", err)
	}
	if signer == nil {
		return nil, nil, jobs.ErrReceiptSigningUnavailable
	}
	nodeID, err := aep.ResolveNodeID(signer, o.receiptNodeIDValue())
	if err != nil {
		return nil, nil, jobs.ErrReceiptSigningUnavailable
	}
	outputSHA := "sha256:" + sha256Hex(strings.Join(outputDigests, "\n"))
	receipt, err := aep.BuildSignedRunJobTemplateReceipt(signer, nodeID, req.JobID, bindingSHA, outputSHA, time.Now())
	if err != nil {
		return nil, nil, jobs.ErrReceiptSigningUnavailable
	}
	m, err := receipt.ToMap()
	if err != nil {
		return nil, nil, jobs.ErrReceiptSigningUnavailable
	}
	usage := make(map[string]any, len(attested.Usage)+6)
	for k, v := range attested.Usage {
		usage[k] = v
	}
	usage["action"] = aep.RunJobTemplateAction
	usage["origin"] = jobs.OriginDispatched
	usage["org_id"] = req.OrgID
	usage["manifest_sha256"] = bindingSHA
	usage["signed"] = true
	return m, usage, nil
}

// canonicalJSONSHA256 hashes v as Python json.dumps(sort_keys=True,
// separators=(",", ":")) would serialize it, so a platform verifier can
// recompute the digest from the reported binding object.
func canonicalJSONSHA256(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	canonical, err := jobs.NormalizeTemplateParams(raw)
	if err != nil {
		return "", err
	}
	return "sha256:" + sha256Hex(string(canonical)), nil
}

// resolveInputs opens every source through the already-open workspace root,
// copies it into a private per-run snapshot, and hashes the bytes while writing
// that snapshot. Builtins consume only the staged paths, so InputHashes describe
// the bytes they see rather than an earlier by-name read of a mutable source.
func (o liveTemplateRunOps) resolveInputs(ctx context.Context, files []jobs.TemplateInputFile, workspaceRoot, inputRoot *os.Root, inputDir string, maxBytes int64) ([]string, []string, []string, error) {
	paths := make([]string, 0, len(files))
	rels := make([]string, 0, len(files))
	hashes := make([]string, 0, len(files))
	stagedHashes := make(map[string]string, len(files))
	stagedSizes := make(map[string]int64, len(files))
	var declaredBytes int64
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		rel := filepath.FromSlash(f.NodePath)
		if digest, ok := stagedHashes[rel]; ok {
			size := stagedSizes[rel]
			if err := f.VerifyExpectedContent(digest, size); err != nil {
				return nil, nil, nil, err
			}
			if size > maxBytes-declaredBytes {
				return nil, nil, nil, fmt.Errorf("declared input bytes exceed %d-byte limit", maxBytes)
			}
			declaredBytes += size
			paths = append(paths, filepath.Join(inputDir, rel))
			rels = append(rels, rel)
			hashes = append(hashes, digest)
			continue
		}
		if err := jobs.DenyBotProfilesPath(filepath.Join(workspaceRoot.Name(), rel)); err != nil {
			return nil, nil, nil, fmt.Errorf("input file %q is not present on this node", f.NodePath)
		}
		src, err := workspaceRoot.Open(rel)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("open input %q: %w", f.NodePath, err)
		}
		info, statErr := src.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			return nil, nil, nil, errors.Join(
				fmt.Errorf("input file %q is not present on this node", f.NodePath),
				wrapTemplateError(statErr, "stat input %q", f.NodePath),
				closeTemplateRootFile(src, "input source"),
			)
		}
		if info.Size() < 0 || info.Size() > maxBytes-declaredBytes {
			return nil, nil, nil, errors.Join(
				fmt.Errorf("declared input bytes exceed %d-byte limit at %q", maxBytes, f.NodePath),
				closeTemplateRootFile(src, "input source"),
			)
		}
		parent := filepath.Dir(rel)
		if parent != "." {
			if err := inputRoot.MkdirAll(parent, 0o700); err != nil {
				return nil, nil, nil, errors.Join(
					fmt.Errorf("create staging directory for input %q: %w", f.NodePath, err),
					closeTemplateRootFile(src, "input source"),
				)
			}
		}
		dst, err := inputRoot.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, nil, nil, errors.Join(
				fmt.Errorf("stage input %q: %w", f.NodePath, err),
				closeTemplateRootFile(src, "input source"),
			)
		}
		h := sha256.New()
		copyLimit := maxBytes - declaredBytes
		expectedLimitsCopy := f.ExpectedBytes != nil && *f.ExpectedBytes <= copyLimit
		if expectedLimitsCopy {
			copyLimit = *f.ExpectedBytes
		}
		copied, copyErr := copyTemplateWithContextLimit(ctx, io.MultiWriter(dst, h), src, copyLimit)
		if expectedLimitsCopy && errors.Is(copyErr, errTemplateCopyLimit) {
			copyErr = fmt.Errorf("input does not match expected_bytes: %w", copyErr)
		}
		closeSrcErr := src.Close()
		chmodErr := dst.Chmod(0o400)
		closeDstErr := dst.Close()
		if stageErr := errors.Join(
			wrapTemplateError(copyErr, "copy input %q", f.NodePath),
			wrapTemplateError(closeSrcErr, "close input %q", f.NodePath),
			wrapTemplateError(chmodErr, "make staged input %q read-only", f.NodePath),
			wrapTemplateError(closeDstErr, "close staged input %q", f.NodePath),
		); stageErr != nil {
			return nil, nil, nil, stageErr
		}
		digest := "sha256:" + hex.EncodeToString(h.Sum(nil))
		if err := f.VerifyExpectedContent(digest, copied); err != nil {
			return nil, nil, nil, err
		}
		stagedHashes[rel] = digest
		stagedSizes[rel] = copied
		declaredBytes += copied
		paths = append(paths, filepath.Join(inputDir, rel))
		rels = append(rels, rel)
		hashes = append(hashes, digest)
	}
	return paths, rels, hashes, nil
}

// verifyStagedTemplateInputs detects a builtin that changed one of its staged
// inputs. Together with copy-time hashing, this makes the reported digest the
// digest of the stable snapshot available throughout execution.
func verifyStagedTemplateInputs(ctx context.Context, inputRoot *os.Root, rels, hashes []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, rel := range rels {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := inputRoot.Open(rel)
		if err != nil {
			return fmt.Errorf("reopen staged input %q: %w", filepath.ToSlash(rel), err)
		}
		digest, _, hashErr := sha256OpenFile(ctx, f)
		closeErr := f.Close()
		if hashErr != nil {
			return errors.Join(
				fmt.Errorf("rehash staged input %q: %w", filepath.ToSlash(rel), hashErr),
				wrapTemplateError(closeErr, "close staged input %q", filepath.ToSlash(rel)),
			)
		}
		if closeErr != nil {
			return fmt.Errorf("close staged input %q: %w", filepath.ToSlash(rel), closeErr)
		}
		if got := "sha256:" + digest; got != hashes[i] {
			return fmt.Errorf("staged input %q changed while builtin was running", filepath.ToSlash(rel))
		}
	}
	return nil
}

// collectOutputs opens every builtin-returned path relative to the already-open
// per-run output root. os.Root follows only symlinks that remain beneath that
// root and opens the validated target directly, closing both the sibling-path
// gap and the validate-then-open race.
func (o liveTemplateRunOps) collectOutputs(ctx context.Context, outRoot *os.Root, relOut string, outRels []string, maxFiles, maxEntries int, maxBytes int64) ([]worker.TemplateOutput, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := validateTemplateOutputTree(outRoot, outRels, maxFiles, maxEntries, maxBytes); err != nil {
		return nil, nil, err
	}
	outputs := make([]worker.TemplateOutput, 0, len(outRels))
	digests := make([]string, 0, len(outRels))
	remainingBytes := maxBytes
	for _, rel := range outRels {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if rel == "" || rel == "." || filepath.IsAbs(rel) || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
			return nil, nil, fmt.Errorf("output %q is not a canonical path beneath the per-run output directory", rel)
		}
		f, err := outRoot.Open(rel)
		if err != nil {
			return nil, nil, fmt.Errorf("open output %q beneath the per-run output directory: %w", rel, err)
		}
		before, statErr := artifact.Capture(f)
		if statErr != nil {
			return nil, nil, errors.Join(
				fmt.Errorf("output %q was not written as a file", rel),
				wrapTemplateError(statErr, "stat output %q", rel),
				closeTemplateRootFile(f, "output"),
			)
		}
		hash := o.hashOutput
		if hash == nil {
			hash = sha256OpenFileLimit
		}
		digest, size, hashErr := hash(ctx, f, remainingBytes)
		after, identityErr := artifact.Capture(f)
		closeErr := f.Close()
		if hashErr != nil {
			return nil, nil, errors.Join(
				fmt.Errorf("hash output %q: %w", rel, hashErr),
				wrapTemplateError(closeErr, "close output %q", rel),
			)
		}
		if closeErr != nil {
			return nil, nil, fmt.Errorf("close output %q: %w", rel, closeErr)
		}
		if identityErr != nil || before != after || size != before.Bytes {
			return nil, nil, errors.Join(fmt.Errorf("output %q changed while hashing", rel), identityErr)
		}
		generation, err := before.Generation("sha256:" + digest)
		if err != nil {
			return nil, nil, fmt.Errorf("output %q generation: %w", rel, err)
		}
		remainingBytes -= size
		outputs = append(outputs, worker.TemplateOutput{
			Path:       filepath.ToSlash(filepath.Join(relOut, rel)),
			SHA256:     "sha256:" + digest,
			Bytes:      size,
			Generation: generation,
		})
		digests = append(digests, "sha256:"+digest)
	}
	return outputs, digests, nil
}

// validateTemplateOutputTree bounds what will be retained, not merely what a
// builtin reports. Otherwise an unreported file could bypass both caps and live
// forever beside an accepted output. The total-entry cap counts directories as
// well as files so empty-directory/inode growth cannot bypass the byte and file
// ceilings. Symlinks and special files are rejected so counting and later lazy
// reads have one unambiguous regular-file meaning.
func validateTemplateOutputTree(outRoot *os.Root, outRels []string, maxFiles, maxEntries int, maxBytes int64) error {
	if len(outRels) > maxFiles {
		return fmt.Errorf("builtin reported %d outputs; limit is %d", len(outRels), maxFiles)
	}
	want := make(map[string]struct{}, len(outRels))
	for _, rel := range outRels {
		if rel == "" || rel == "." || filepath.IsAbs(rel) || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
			return fmt.Errorf("output %q is not a canonical path beneath the per-run output directory", rel)
		}
		rel = filepath.ToSlash(rel)
		if _, duplicate := want[rel]; duplicate {
			return fmt.Errorf("output %q was reported more than once", rel)
		}
		want[rel] = struct{}{}
	}

	seen := make(map[string]struct{}, len(outRels))
	var fileCount int
	var entryCount int
	var total int64
	err := fs.WalkDir(outRoot.FS(), ".", func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		entryCount++
		if entryCount > maxEntries {
			return fmt.Errorf("output tree contains %d entries; limit is %d", entryCount, maxEntries)
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("output tree entry %q is not a regular file", name)
		}
		name = path.Clean(name)
		if _, reported := want[name]; !reported {
			return fmt.Errorf("builtin left unreported output file %q", name)
		}
		fileCount++
		if fileCount > maxFiles {
			return fmt.Errorf("output tree contains more than %d files", maxFiles)
		}
		if info.Size() < 0 || info.Size() > maxBytes-total {
			return fmt.Errorf("output bytes exceed %d-byte limit", maxBytes)
		}
		total += info.Size()
		seen[name] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}
	for name := range want {
		if _, ok := seen[name]; !ok {
			return fmt.Errorf("reported output %q was not written as a regular file", name)
		}
	}
	return nil
}

// signRunJobTemplateReceipt builds the signed AEP v2 run_job_template receipt
// when CITADEL_SIGN_AEP_RECEIPTS is truthy. Fail-open: any error yields no
// receipt (the run still succeeds), mirroring signAppDeployReceipt.
//
// servingNodeID is the node id this worker serves under, the same value its
// heartbeat/usage records publish (citadel-cli#1645). The verifier compares the
// receipt against that serving id, not the fabric node id. Empty falls back to
// the signer's key fingerprint in aep.ResolveNodeID.
func signRunJobTemplateReceipt(req worker.TemplateRunRequest, outputDigests []string, servingNodeID ...string) map[string]any {
	if !update.IsTruthy(os.Getenv("CITADEL_SIGN_AEP_RECEIPTS")) {
		return nil
	}
	node := ""
	if len(servingNodeID) > 0 {
		node = servingNodeID[0]
	}
	return signRunJobTemplateReceiptWith(nodeidentity.Convergent(network.GetNodeConfigDir()), req, outputDigests, node)
}

// signRunJobTemplateReceiptWith is signRunJobTemplateReceipt with an explicit
// signer, so the steps binding (citadel-cli#1445) is signed by the same key as
// the receipt it binds. It does not check CITADEL_SIGN_AEP_RECEIPTS.
func signRunJobTemplateReceiptWith(signer aep.Signer, req worker.TemplateRunRequest, outputDigests []string, node string) map[string]any {
	nodeID, err := aep.ResolveNodeID(signer, node)
	if err != nil {
		Log("template %q: AEP receipt not signed (node id unresolved): %v", req.TemplateKey, err)
		return nil
	}
	// input_sha256 is the approved manifest content hash (what the run is pinned
	// to); output_sha256 hashes the ordered output digests so both sides agree.
	inputSHA := "sha256:" + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(req.ContentHash)), "sha256:")
	outputSHA := "sha256:" + sha256Hex(strings.Join(outputDigests, "\n"))
	receipt, err := aep.BuildSignedRunJobTemplateReceipt(signer, nodeID, req.JobID, inputSHA, outputSHA, time.Now())
	if err != nil {
		Log("template %q: AEP receipt not signed: %v", req.TemplateKey, err)
		return nil
	}
	m, err := receipt.ToMap()
	if err != nil {
		Log("template %q: AEP receipt not attached: %v", req.TemplateKey, err)
		return nil
	}
	return m
}

// sanitizeTemplateSegment keeps a payload-derived value safe as a single path
// segment. The resulting relative path is interpreted only by an os.Root.
func sanitizeTemplateSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "unknown"
	}
	return out
}

// sha256OpenFile streams an already-open file into sha256. Keeping validation,
// hashing, and sizing on one handle avoids reopening a raced path by name.
func sha256OpenFile(ctx context.Context, f *os.File) (string, int64, error) {
	h := sha256.New()
	n, err := copyTemplateWithContext(ctx, h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func sha256OpenFileLimit(ctx context.Context, f *os.File, maxBytes int64) (string, int64, error) {
	h := sha256.New()
	n, err := copyTemplateWithContextLimit(ctx, h, f, maxBytes)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func copyTemplateWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	return copyTemplateWithContextLimit(ctx, dst, src, int64(^uint64(0)>>1))
}

var errTemplateCopyLimit = errors.New("template copy byte limit exceeded")

type templateCopyLimitError struct{ max int64 }

func (e templateCopyLimitError) Error() string {
	return fmt.Sprintf("byte limit of %d exceeded", e.max)
}

func (e templateCopyLimitError) Unwrap() error {
	return errTemplateCopyLimit
}

// copyTemplateWithContextLimit refuses before writing the byte that would cross
// maxBytes. The pre-copy Stat check makes ordinary oversized inputs cheap; this
// streaming check closes the race where a source grows after Stat. At most one
// excess byte is read, even when the declared expectation is much smaller than
// the normal copy buffer. No addition can overflow a max-int64 allowance.
func copyTemplateWithContextLimit(ctx context.Context, dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	if maxBytes < 0 {
		return 0, fmt.Errorf("byte limit must not be negative")
	}
	buf := make([]byte, 128*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		readSize := len(buf)
		if remaining := maxBytes - written; remaining < int64(readSize) {
			readSize = int(remaining) + 1
		}
		nr, readErr := src.Read(buf[:readSize])
		if nr > 0 {
			if err := ctx.Err(); err != nil {
				return written, err
			}
			if int64(nr) > maxBytes-written {
				return written, templateCopyLimitError{max: maxBytes}
			}
			nw, writeErr := dst.Write(buf[:nr])
			written += int64(nw)
			if writeErr != nil {
				return written, writeErr
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if err := ctx.Err(); err != nil {
					return written, err
				}
				return written, nil
			}
			return written, readErr
		}
	}
}

func newTemplateAttemptSegment() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("allocate template attempt namespace: %w", err)
	}
	return "attempt-" + hex.EncodeToString(id[:]), nil
}

func cleanupTemplateAttempt(workspaceRoot, inputRoot, outRoot *os.Root, relRun string) error {
	return errors.Join(
		closeTemplateRoot(inputRoot, "input staging root"),
		closeTemplateRoot(outRoot, "output root"),
		removeTemplateAttempt(workspaceRoot, relRun),
	)
}

func finishTemplateAttempt(workspaceRoot, inputRoot, outRoot *os.Root, relRun, relInputs string) error {
	if err := errors.Join(
		closeTemplateRoot(inputRoot, "input staging root"),
		closeTemplateRoot(outRoot, "output root"),
		wrapTemplateError(workspaceRoot.RemoveAll(relInputs), "remove input staging directory"),
	); err != nil {
		return errors.Join(err, removeTemplateAttempt(workspaceRoot, relRun))
	}
	marker := filepath.Join(relRun, templateCompleteMarker)
	if err := workspaceRoot.WriteFile(marker, []byte(templateCompleteBody), 0o400); err != nil {
		return errors.Join(
			fmt.Errorf("mark template attempt complete: %w", err),
			removeTemplateAttempt(workspaceRoot, relRun),
		)
	}
	return nil
}

func removeTemplateAttempt(workspaceRoot *os.Root, relRun string) error {
	return wrapTemplateError(workspaceRoot.RemoveAll(relRun), "remove template attempt directory")
}

func closeTemplateRoot(root *os.Root, name string) error {
	if root == nil {
		return nil
	}
	return wrapTemplateError(root.Close(), "close %s", name)
}

func closeTemplateRootFile(file *os.File, name string) error {
	if file == nil {
		return nil
	}
	return wrapTemplateError(file.Close(), "close %s", name)
}

func wrapTemplateError(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf(format+": %w", append(args, err)...)
}

// pruneRetainedTemplateAttempts removes only completed, attempt-shaped
// namespaces older than retention. An attempt with an inputs directory is
// active or incomplete and is preserved even if very old; this prevents a
// watchdog-abandoned goroutine from losing paths it may still own. Successful
// pre-marker attempts are recognized by the legacy out-without-inputs shape.
// After attempt pruning, now-empty job and template parents are removed so
// unique job IDs do not leave one permanent inode each; non-empty parents are
// always preserved.
func pruneRetainedTemplateAttempts(workspaceRoot *os.Root, now time.Time, retention time.Duration) error {
	if retention <= 0 {
		return fmt.Errorf("template output retention must be positive")
	}
	templateGCMu.Lock()
	defer templateGCMu.Unlock()

	if _, err := workspaceRoot.Stat("templates"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	templates, err := fs.ReadDir(workspaceRoot.FS(), "templates")
	if err != nil {
		return err
	}
	cutoff := now.Add(-retention)
	for _, templateEntry := range templates {
		if !templateEntry.IsDir() {
			continue
		}
		templateRel := path.Join("templates", templateEntry.Name())
		jobsEntries, err := fs.ReadDir(workspaceRoot.FS(), templateRel)
		if err != nil {
			return err
		}
		for _, jobEntry := range jobsEntries {
			if !jobEntry.IsDir() {
				continue
			}
			jobRel := path.Join(templateRel, jobEntry.Name())
			attempts, err := fs.ReadDir(workspaceRoot.FS(), jobRel)
			if err != nil {
				return err
			}
			for _, attemptEntry := range attempts {
				if !attemptEntry.IsDir() || !isTemplateAttemptSegment(attemptEntry.Name()) {
					continue
				}
				attemptRelSlash := path.Join(jobRel, attemptEntry.Name())
				attemptRel := filepath.FromSlash(attemptRelSlash)
				completedAt, eligible, err := templateAttemptCompletionTime(workspaceRoot, attemptRel)
				if err != nil {
					return fmt.Errorf("inspect %s: %w", attemptRelSlash, err)
				}
				// "Older than" is strict: an attempt exactly at the cutoff is
				// retained until the next sweep.
				if !eligible || !completedAt.Before(cutoff) {
					continue
				}
				if err := workspaceRoot.RemoveAll(attemptRel); err != nil {
					return fmt.Errorf("remove expired attempt %s: %w", attemptRelSlash, err)
				}
			}
			if err := removeTemplateDirIfEmpty(workspaceRoot, filepath.FromSlash(jobRel)); err != nil {
				return fmt.Errorf("remove empty template job directory %s: %w", jobRel, err)
			}
		}
		if err := removeTemplateDirIfEmpty(workspaceRoot, filepath.FromSlash(templateRel)); err != nil {
			return fmt.Errorf("remove empty template directory %s: %w", templateRel, err)
		}
	}
	return nil
}

// removeTemplateDirIfEmpty removes one internal GC parent only when it has no
// children. A concurrent attempt may populate the directory between ReadDir and
// Remove; re-reading after a failed removal treats that now-non-empty directory
// as protected rather than turning a benign race into a failed template run.
func removeTemplateDirIfEmpty(workspaceRoot *os.Root, rel string) error {
	entries, err := fs.ReadDir(workspaceRoot.FS(), filepath.ToSlash(rel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(entries) != 0 {
		return nil
	}
	if err := workspaceRoot.Remove(rel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		entries, readErr := fs.ReadDir(workspaceRoot.FS(), filepath.ToSlash(rel))
		if errors.Is(readErr, os.ErrNotExist) {
			return nil
		}
		if readErr == nil && len(entries) != 0 {
			return nil
		}
		return errors.Join(err, wrapTemplateError(readErr, "re-read directory after failed removal"))
	}
	return nil
}

func templateAttemptCompletionTime(workspaceRoot *os.Root, relRun string) (time.Time, bool, error) {
	// An input snapshot is authoritative evidence that the attempt is active or
	// incomplete. Check it before any marker so a corrupt, forged, or partially
	// transitioned marker can never make GC remove paths a live goroutine owns.
	if _, err := workspaceRoot.Lstat(filepath.Join(relRun, "inputs")); err == nil {
		return time.Time{}, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, err
	}

	markerPath := filepath.Join(relRun, templateCompleteMarker)
	markerLstat, err := workspaceRoot.Lstat(markerPath)
	if err == nil {
		if !markerLstat.Mode().IsRegular() {
			return time.Time{}, false, fmt.Errorf("completion marker is not a regular file")
		}
		marker, openErr := workspaceRoot.Open(markerPath)
		if openErr != nil {
			return time.Time{}, false, fmt.Errorf("open completion marker: %w", openErr)
		}
		markerInfo, statErr := marker.Stat()
		if statErr != nil {
			return time.Time{}, false, errors.Join(
				fmt.Errorf("stat completion marker: %w", statErr),
				closeTemplateRootFile(marker, "completion marker"),
			)
		}
		if !markerInfo.Mode().IsRegular() || !os.SameFile(markerLstat, markerInfo) {
			return time.Time{}, false, errors.Join(
				fmt.Errorf("completion marker changed while it was inspected"),
				closeTemplateRootFile(marker, "completion marker"),
			)
		}
		if markerInfo.Size() != int64(len(templateCompleteBody)) {
			return time.Time{}, false, errors.Join(
				fmt.Errorf("completion marker has invalid size"),
				closeTemplateRootFile(marker, "completion marker"),
			)
		}
		body, readErr := io.ReadAll(io.LimitReader(marker, int64(len(templateCompleteBody)+1)))
		closeErr := marker.Close()
		if readErr != nil || closeErr != nil {
			return time.Time{}, false, errors.Join(
				wrapTemplateError(readErr, "read completion marker"),
				wrapTemplateError(closeErr, "close completion marker"),
			)
		}
		if string(body) != templateCompleteBody {
			return time.Time{}, false, fmt.Errorf("completion marker has invalid contents")
		}
		return markerInfo.ModTime(), true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, err
	}

	// Backward compatibility for successful v2.175.0 attempts: successful
	// completion removed inputs and retained out, but wrote no marker.
	outInfo, err := workspaceRoot.Lstat(filepath.Join(relRun, "out"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	if !outInfo.IsDir() {
		return time.Time{}, false, fmt.Errorf("legacy output path is not a directory")
	}
	attemptInfo, err := workspaceRoot.Lstat(relRun)
	if err != nil {
		return time.Time{}, false, err
	}
	return attemptInfo.ModTime(), true, nil
}

func isTemplateAttemptSegment(name string) bool {
	const prefix = "attempt-"
	if len(name) != len(prefix)+32 || !strings.HasPrefix(name, prefix) {
		return false
	}
	for _, c := range name[len(prefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
