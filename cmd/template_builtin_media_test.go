package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func TestMediaFetchUnavailable(t *testing.T) {
	if _, ok := lookupBuiltinTemplateRunner("media-fetch"); ok {
		t.Fatal("media-fetch must remain unavailable without confined network egress")
	}
	if _, ok := lookupBuiltinTemplateRunner(videoFramesBuiltinName); !ok {
		t.Fatal("video-frames handler not registered")
	}
	request := verifiedTemplateRequest(t, worker.TemplateRunRequest{
		JobID: "job", TemplateKey: "media-fetch",
		Runner:      json.RawMessage(`{"kind":"builtin","handler":"media-fetch"}`),
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"url":{"type":"string"}}}`),
		Params:      json.RawMessage(`{"url":"https://example.com/"}`),
	})
	ops := liveTemplateRunOps{workspaceDir: t.TempDir(), nodeID: "n1"}
	if _, err := ops.Run(context.Background(), request); !errors.Is(err, worker.ErrTemplateUnknownHandler) {
		t.Fatalf("media-fetch should be refused as an unknown handler: %v", err)
	}
}

func mediaArg(args []string, flag string) string {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func mediaFramesFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "video.mp4")
	if err := os.WriteFile(path, videoComposeTestMP4(true), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mediaFramesFake(t *testing.T, calls *[][]string) mediaToolsDeps {
	t.Helper()
	var jpegBytes bytes.Buffer
	if err := jpeg.Encode(&jpegBytes, image.NewRGBA(image.Rect(0, 0, 32, 18)), nil); err != nil {
		t.Fatal(err)
	}
	return mediaToolsDeps{look: func(s string) (string, error) { return s, nil }, run: func(_ context.Context, _ string, args []string) (videoComposeCommandOutput, error) {
		*calls = append(*calls, args)
		if mediaArg(args, "-protocol_whitelist") != "file" || mediaArg(args, "-f") != "mov" || mediaArg(args, "-enable_drefs") != "0" {
			t.Fatal("unconfined input")
		}
		return videoComposeCommandOutput{}, os.WriteFile(args[len(args)-1], jpegBytes.Bytes(), 0600)
	}}
}

func TestVideoFramesCandidatesAndDataURIs(t *testing.T) {
	dir := t.TempDir()
	var calls [][]string
	outputs, err := runVideoFramesBuiltin(context.Background(), json.RawMessage(`{"timestamps":[1,10.5]}`), []string{mediaFramesFixture(t)}, dir, mediaFramesFake(t, &calls))
	if err != nil {
		t.Fatal(err)
	}
	if len(outputs) != 7 || len(calls) != 6 {
		t.Fatalf("outputs %v calls %d", outputs, len(calls))
	}
	wantTimes := []string{"0", "1", "4", "8.5", "10.5", "13.5"}
	for i, args := range calls {
		if mediaArg(args, "-ss") != wantTimes[i] || mediaArg(args, "-q:v") != "4" || mediaArg(args, "-vf") != "scale=640:2160:force_original_aspect_ratio=decrease" {
			t.Fatalf("wrong seek/quality/scale %v", args)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "frames.json"))
	if err != nil {
		t.Fatal(err)
	}
	var frames map[string][]videoFrameCandidate
	if err := json.Unmarshal(raw, &frames); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 || frames["1"][0].Offset != -1 || frames["10.5"][2].Offset != 3 {
		t.Fatalf("incorrect candidates: %s", raw)
	}
	index := 1
	for _, key := range []string{"1", "10.5"} {
		for _, candidate := range frames[key] {
			data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(candidate.DataURI, "data:image/jpeg;base64,"))
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.ReadFile(filepath.Join(dir, outputs[index]))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(data, file) {
				t.Fatal("URI differs from JPEG file")
			}
			index++
		}
	}
}

func TestVideoFramesRejectsInvalidInputs(t *testing.T) {
	input := mediaFramesFixture(t)
	deps := mediaToolsDeps{look: func(string) (string, error) { t.Fatal("invalid input reached tools"); return "", nil }}
	for _, raw := range []string{`{}`, `{"timestamps":[]}`, `{"timestamps":[-1]}`, `{"timestamps":["1"]}`, `{"timestamps":[1,1]}`, `{"timestamps":[0],"candidates_per_t":4}`, `{"timestamps":[0],"width":0}`, `{"timestamps":[0],"jpeg_quality":32}`, `{"timestamps":[0],"path":"/etc/passwd"}`} {
		if _, err := runVideoFramesBuiltin(context.Background(), json.RawMessage(raw), []string{input}, t.TempDir(), deps); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	if err := os.WriteFile(input, videoComposeTestMP4(false), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runVideoFramesBuiltin(context.Background(), json.RawMessage(`{"timestamps":[0]}`), []string{input}, t.TempDir(), deps); err == nil {
		t.Fatal("accepted external media references")
	}
}

func TestVideoFramesOptionsAndOutputFailures(t *testing.T) {
	input := mediaFramesFixture(t)
	for _, count := range []int{1, 2} {
		var calls [][]string
		params := json.RawMessage(fmt.Sprintf(`{"timestamps":[10],"candidates_per_t":%d,"width":320,"jpeg_quality":8}`, count))
		outputs, err := runVideoFramesBuiltin(context.Background(), params, []string{input}, t.TempDir(), mediaFramesFake(t, &calls))
		if err != nil {
			t.Fatal(err)
		}
		if len(outputs) != count+1 || len(calls) != count {
			t.Fatal("candidate count ignored")
		}
		if mediaArg(calls[0], "-q:v") != "8" || !strings.HasPrefix(mediaArg(calls[0], "-vf"), "scale=320:") {
			t.Fatal("explicit image options ignored")
		}
	}
	for _, failure := range []string{"command", "missing", "invalid", "oversized"} {
		t.Run(failure, func(t *testing.T) {
			deps := mediaToolsDeps{look: func(s string) (string, error) { return s, nil }, run: func(_ context.Context, _ string, args []string) (videoComposeCommandOutput, error) {
				if failure == "command" {
					return videoComposeCommandOutput{}, errors.New("failed")
				}
				if failure == "missing" {
					return videoComposeCommandOutput{}, nil
				}
				raw := []byte("not JPEG")
				if failure == "oversized" {
					raw = make([]byte, videoFramesMaxJPEG+1)
				}
				return videoComposeCommandOutput{}, os.WriteFile(args[len(args)-1], raw, 0600)
			}}
			if _, err := runVideoFramesBuiltin(context.Background(), json.RawMessage(`{"timestamps":[10]}`), []string{input}, t.TempDir(), deps); err == nil {
				t.Fatal("accepted invalid frame output")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls [][]string
	if _, err := runVideoFramesBuiltin(ctx, json.RawMessage(`{"timestamps":[10]}`), []string{input}, t.TempDir(), mediaFramesFake(t, &calls)); !errors.Is(err, context.Canceled) || len(calls) != 0 {
		t.Fatalf("canceled extraction: %v, calls %d", err, len(calls))
	}
}

func TestMediaTemplateDispatchAndWorkspaceBoundary(t *testing.T) {
	original, ok := lookupBuiltinTemplateRunner(videoFramesBuiltinName)
	if !ok {
		t.Fatal("production handler not registered")
	}
	t.Cleanup(func() { RegisterBuiltinTemplateRunner(videoFramesBuiltinName, original.plain) })
	var calls [][]string
	deps := mediaFramesFake(t, &calls)
	RegisterBuiltinTemplateRunner(videoFramesBuiltinName, func(ctx context.Context, p json.RawMessage, in []string, out string) ([]string, error) {
		return runVideoFramesBuiltin(ctx, p, in, out, deps)
	})
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "video.mp4"), videoComposeTestMP4(true), 0600); err != nil {
		t.Fatal(err)
	}
	times := make([]int, 15)
	for i := range times {
		times[i] = i * 10
	}
	params, _ := json.Marshal(map[string]any{"timestamps": times})
	req := verifiedTemplateRequest(t, worker.TemplateRunRequest{
		JobID: "job", TemplateKey: videoFramesBuiltinName,
		Runner:      json.RawMessage(`{"kind":"builtin","handler":"video-frames"}`),
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"timestamps":{"type":"array","items":{"type":"number"}}}}`),
		Params:      params,
		InputFiles:  json.RawMessage(`[{"path":"video.mp4","node_path":"video.mp4","node_id":"n1"}]`),
	})
	ops := liveTemplateRunOps{workspaceDir: ws, nodeID: "n1"}
	res, err := ops.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Outputs) != 46 {
		t.Fatalf("outputs %d, want 46", len(res.Outputs))
	}
	for _, ref := range []string{`[{"path":"../outside.mp4","node_path":"../outside.mp4","node_id":"n1"}]`, `[{"path":"escape.mp4","node_path":"escape.mp4","node_id":"n1"}]`} {
		outside := mediaFramesFixture(t)
		if strings.Contains(ref, "escape.mp4") {
			if err := os.Symlink(outside, filepath.Join(ws, "escape.mp4")); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
		}
		req.InputFiles = json.RawMessage(ref)
		before := len(calls)
		if _, err := ops.Run(context.Background(), req); err == nil {
			t.Fatal("workspace escape accepted")
		}
		if len(calls) != before {
			t.Fatal("workspace escape reached tool")
		}
	}
}

func TestVideoFramesLocalPerformance(t *testing.T) {
	requireCmdNativeOptIn(t, "video frame extraction")
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "video.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=5", "-t", "20", "-c:v", "libx264", "-threads", "1", "-g", "5", input).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	deps := liveMediaToolsDeps()
	// Exercise real FFmpeg extraction, independent of host cgroup delegation.
	// The existing process tests cover the production resource wrapper.
	deps.run = func(ctx context.Context, bin string, args []string) (videoComposeCommandOutput, error) {
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		return videoComposeCommandOutput{stderr: out}, err
	}
	start := time.Now()
	times := make([]int, 15)
	for i := range times {
		times[i] = i + 2
	}
	params, _ := json.Marshal(map[string]any{"timestamps": times})
	outputs, err := runVideoFramesBuiltin(ctx, params, []string{input}, t.TempDir(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if len(outputs) != 46 {
		t.Fatal("missing candidates")
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("45 frames took %s", elapsed)
	} else {
		t.Logf("45 JPEG candidates: %s", elapsed)
	}
}
