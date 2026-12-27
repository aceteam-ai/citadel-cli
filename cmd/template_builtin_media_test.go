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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func TestMediaBuiltinsRegistered(t *testing.T) {
	for _, name := range []string{mediaFetchBuiltinName, videoFramesBuiltinName} {
		if _, ok := lookupBuiltinTemplateRunner(name); !ok {
			t.Fatalf("missing production builtin %s", name)
		}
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

func TestMediaFetchModes(t *testing.T) {
	for _, mode := range []string{"video", "audio", "info"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			params := map[string]any{"url": "https://example.com/video?a=1&x=$(touch nope)"}
			if mode == "audio" {
				params["audio_only"] = true
			}
			if mode == "info" {
				params["info_only"] = true
			}
			var calls [][]string
			deps := mediaToolsDeps{
				look: func(name string) (string, error) {
					if mode == "info" && name == "ffmpeg" {
						t.Fatal("metadata-only mode needs no ffmpeg")
					}
					return filepath.Join(dir, name), nil
				},
				run: func(_ context.Context, bin string, args []string) (videoComposeCommandOutput, error) {
					calls = append(calls, args)
					if filepath.Base(bin) == "yt-dlp" {
						for _, flag := range []string{"--ignore-config", "--no-plugin-dirs", "--no-cache-dir", "--no-playlist"} {
							if !containsString(args, flag) {
								t.Errorf("missing %s", flag)
							}
						}
						if mediaArg(args, "--js-runtimes") != "node:"+filepath.Join(dir, "node") {
							t.Fatal("missing node runtime")
						}
						if args[len(args)-2] != "--" || args[len(args)-1] != params["url"] {
							t.Fatal("URL was not a single terminated argument")
						}
						if mode == "info" {
							if !containsString(args, "--skip-download") || containsString(args, "--no-simulate") {
								t.Fatal("metadata mode downloads")
							}
						} else {
							name := "video.mp4"
							if mode == "audio" {
								name = "audio.m4a"
								if mediaArg(args, "--audio-format") != "m4a" {
									t.Fatal("wrong audio output")
								}
							} else if !strings.Contains(mediaArg(args, "-f"), "height<=720") {
								t.Fatal("missing default height")
							}
							if err := os.WriteFile(filepath.Join(dir, name), videoComposeTestMP4(true), 0600); err != nil {
								t.Fatal(err)
							}
						}
						return videoComposeCommandOutput{stdout: []byte(`{"title":"Demo","uploader":"Author","description":"Amounts","duration":780,"language":"fr","categories":["Food"],"tags":["recipe"],"chapters":[{"start_time":0,"title":"Start"}],"url":"private transport URL","http_headers":{"Cookie":"secret"}}`)}, nil
					}
					if mediaArg(args, "-c:a") != "copy" {
						t.Fatal("downloaded audio should be extracted without re-encoding")
					}
					if err := os.WriteFile(args[len(args)-1], []byte("audio"), 0600); err != nil {
						t.Fatal(err)
					}
					return videoComposeCommandOutput{}, nil
				},
			}
			raw, _ := json.Marshal(params)
			outputs, err := runMediaFetchBuiltin(context.Background(), raw, nil, dir, deps)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"info.json"}
			if mode == "audio" {
				want = append(want, "audio.m4a")
			}
			if mode == "video" {
				want = append(want, "video.mp4", "audio.m4a")
			}
			if !reflect.DeepEqual(outputs, want) {
				t.Fatalf("outputs %v, want %v", outputs, want)
			}
			if (mode == "video" && len(calls) != 2) || (mode != "video" && len(calls) != 1) {
				t.Fatalf("unexpected commands %v", calls)
			}
			info, err := os.ReadFile(filepath.Join(dir, "info.json"))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(info, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != 8 || got["language"] != "fr" || got["description"] != "Amounts" {
				t.Fatalf("metadata lost or leaked: %s", info)
			}
		})
	}
}

func TestMediaFetchRefusesInvalidParamsBeforeTools(t *testing.T) {
	deps := mediaToolsDeps{look: func(string) (string, error) { t.Fatal("invalid params reached tools"); return "", nil }}
	for _, raw := range []string{
		`{}`, `{"url":"file:///etc/passwd"}`, `{"url":"ftp://example.com/a"}`, `{"url":"https:///missing"}`, `{"url":"https://user:pass@example.com/a"}`,
		`{"url":"https://example.com","audio_only":"true"}`, `{"url":"https://example.com","info_only":null}`, `{"url":"https://example.com","max_height":0}`, `{"url":"https://example.com","max_height":720.1}`, `{"url":"https://example.com","exec":"touch nope"}`, `{"URL":"https://example.com"}`,
	} {
		if _, err := runMediaFetchBuiltin(context.Background(), json.RawMessage(raw), nil, t.TempDir(), deps); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestMediaFetchMissingToolsAndFailedDownloads(t *testing.T) {
	for _, missing := range []string{"yt-dlp", "node", "ffmpeg"} {
		deps := mediaToolsDeps{look: func(name string) (string, error) {
			if name == missing {
				return "", errors.New("missing")
			}
			return name, nil
		}}
		if _, err := runMediaFetchBuiltin(context.Background(), json.RawMessage(`{"url":"https://example.com"}`), nil, t.TempDir(), deps); err == nil {
			t.Errorf("accepted missing %s", missing)
		}
	}
	for _, tc := range []struct {
		out  string
		fail bool
	}{{`{}`, true}, {`not json`, false}, {`{}`, false}} {
		deps := mediaToolsDeps{look: func(s string) (string, error) { return s, nil }, run: func(context.Context, string, []string) (videoComposeCommandOutput, error) {
			if tc.fail {
				return videoComposeCommandOutput{}, errors.New("download failed")
			}
			return videoComposeCommandOutput{stdout: []byte(tc.out)}, nil
		}}
		if _, err := runMediaFetchBuiltin(context.Background(), json.RawMessage(`{"url":"https://example.com"}`), nil, t.TempDir(), deps); err == nil {
			t.Fatal("failed or missing download accepted")
		}
	}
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
	for _, name := range []string{mediaFetchBuiltinName, videoFramesBuiltinName} {
		t.Run(name, func(t *testing.T) {
			original, ok := lookupBuiltinTemplateRunner(name)
			if !ok {
				t.Fatal("production handler not registered")
			}
			t.Cleanup(func() { RegisterBuiltinTemplateRunner(name, original.plain) })
			var calls [][]string
			deps := mediaFramesFake(t, &calls)
			if name == mediaFetchBuiltinName {
				deps.run = func(context.Context, string, []string) (videoComposeCommandOutput, error) {
					return videoComposeCommandOutput{stdout: []byte(`{"title":"Demo"}`)}, nil
				}
			}
			RegisterBuiltinTemplateRunner(name, func(ctx context.Context, p json.RawMessage, in []string, out string) ([]string, error) {
				if name == mediaFetchBuiltinName {
					return runMediaFetchBuiltin(ctx, p, in, out, deps)
				}
				return runVideoFramesBuiltin(ctx, p, in, out, deps)
			})
			ws := t.TempDir()
			if err := os.WriteFile(filepath.Join(ws, "video.mp4"), videoComposeTestMP4(true), 0600); err != nil {
				t.Fatal(err)
			}
			req := worker.TemplateRunRequest{JobID: "job", TemplateKey: name, Runner: json.RawMessage(fmt.Sprintf(`{"kind":"builtin","handler":%q}`, name))}
			if name == mediaFetchBuiltinName {
				req.InputSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"url":{"type":"string"},"info_only":{"type":"boolean"}}}`)
				req.Params = json.RawMessage(`{"url":"https://example.com","info_only":true}`)
			} else {
				req.InputSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"timestamps":{"type":"array","items":{"type":"number"}}}}`)
				times := make([]int, 15)
				for i := range times {
					times[i] = i * 10
				}
				req.Params, _ = json.Marshal(map[string]any{"timestamps": times})
				req.InputFiles = json.RawMessage(`[{"path":"video.mp4","node_path":"video.mp4","node_id":"n1"}]`)
			}
			req = verifiedTemplateRequest(t, req)
			ops := liveTemplateRunOps{workspaceDir: ws, nodeID: "n1"}
			res, err := ops.Run(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if name == videoFramesBuiltinName {
				want = 46
			}
			if len(res.Outputs) != want {
				t.Fatalf("outputs %d, want %d", len(res.Outputs), want)
			}
			if name == videoFramesBuiltinName {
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
		})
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
