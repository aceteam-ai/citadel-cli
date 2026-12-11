package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func storyboardFixture(t *testing.T, beatCount, framesPerBeat int) ([]string, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "media"), 0o700); err != nil {
		t.Fatal(err)
	}
	inputs := []string{}
	beats := []map[string]any{}
	windows := []map[string]any{}
	for beat := 0; beat < beatCount; beat++ {
		frames := []map[string]any{}
		for frame := 0; frame < framesPerBeat; frame++ {
			name := fmt.Sprintf("media/frame-%02d-%02d.png", beat, frame)
			path := filepath.Join(root, filepath.FromSlash(name))
			img := image.NewRGBA(image.Rect(0, 0, 160, 90))
			img.Set(0, 0, color.RGBA{R: uint8(beat), G: uint8(frame), A: 255})
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := png.Encode(f, img); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			inputs = append(inputs, path)
			frames = append(frames, map[string]any{"media": name, "caption": fmt.Sprintf("Beat %d frame %d", beat, frame)})
		}
		beats = append(beats, map[string]any{"frames": frames})
		windows = append(windows, map[string]any{"start_ms": beat * 4000, "end_ms": (beat + 1) * 4000})
	}
	story, _ := json.Marshal(map[string]any{"version": 1, "aspect": "16:9", "beats": beats})
	timings, _ := json.Marshal(map[string]any{"version": 1, "beats": windows})
	wave := append([]byte("RIFF"), bytes.Repeat([]byte{0}, 4)...)
	wave = append(wave, []byte("WAVE")...)
	wave = append(wave, bytes.Repeat([]byte{0}, 32)...)
	for name, body := range map[string][]byte{"storyboard.json": story, "timings.json": timings, "narration.wav": wave} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, path)
	}
	return inputs, root
}

func rewriteStoryboardDocument(t *testing.T, root string, mutate func(*storyboardDocument)) {
	t.Helper()
	path := filepath.Join(root, "storyboard.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var story storyboardDocument
	if err := json.Unmarshal(b, &story); err != nil {
		t.Fatal(err)
	}
	mutate(&story)
	b, err = json.Marshal(story)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func rewriteStoryboardTimings(t *testing.T, root string, mutate func(*storyboardTimings)) {
	t.Helper()
	path := filepath.Join(root, "timings.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var timings storyboardTimings
	if err := json.Unmarshal(b, &timings); err != nil {
		t.Fatal(err)
	}
	mutate(&timings)
	b, err = json.Marshal(timings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStoryboardBuiltinPlansSixFramesWithFakeEncoder(t *testing.T) {
	inputs, _ := storyboardFixture(t, 3, 2)
	outDir := t.TempDir()
	var args []string
	var graph string
	deps := storyboardDeps{
		lookFFmpeg: func() (string, error) { return "fake-ffmpeg", nil },
		verifyMP4: func(path string) error {
			if path != filepath.Join(outDir, storyboardOutputName) {
				t.Fatalf("verify path=%q", path)
			}
			return nil
		},
		run: func(_ context.Context, bin string, a []string) ([]byte, error) {
			if bin != "fake-ffmpeg" {
				t.Fatalf("binary=%q", bin)
			}
			args = append([]string(nil), a...)
			for i, v := range a {
				if v == "-filter_complex_script" {
					b, err := os.ReadFile(a[i+1])
					if err != nil {
						t.Fatal(err)
					}
					graph = string(b)
				}
			}
			return nil, os.WriteFile(filepath.Join(outDir, storyboardOutputName), []byte("synthetic mp4"), 0o600)
		},
	}
	got, err := runStoryboardBuiltin(context.Background(), json.RawMessage(`{}`), inputs, outDir, deps)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{storyboardOutputName}) {
		t.Fatalf("outputs=%v", got)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != storyboardOutputName {
		t.Fatalf("scratch not cleaned: %v %v", entries, err)
	}
	if strings.Count(graph, "xfade=transition=fade:duration=0.400") != 5 || strings.Count(graph, "zoompan=") != 6 || strings.Count(graph, "drawtext=") != 7 || !strings.Contains(graph, "loudnorm=I=-14:TP=-2:LRA=11") || !strings.Contains(graph, "concat=n=2:v=1:a=0") {
		t.Fatalf("incomplete filter graph: %s", graph)
	}
	if strings.Count(strings.Join(args, " "), "-protocol_whitelist file") != 7 || !strings.Contains(strings.Join(args, " "), "-t 14.000") {
		t.Fatalf("unsafe or incomplete args: %v", args)
	}
	plan, err := planStoryboard(context.Background(), inputs, storyboardDefaultMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if plan.DurationMS != 12000 || len(plan.Frames) != 6 || plan.Frames[0].StartMS != 0 || plan.Frames[1].StartMS != 2000 || plan.Frames[5].StartMS != 10000 {
		t.Fatalf("plan=%+v", plan)
	}
	if a, b := storyboardFilterGraph(plan, []string{"a", "b", "c", "d", "e", "f"}, "font", "end"), storyboardFilterGraph(plan, []string{"a", "b", "c", "d", "e", "f"}, "font", "end"); a != b {
		t.Fatal("same inputs produced different frame graph")
	}
}

func TestStoryboardBuiltinRefusalsPrecedeEncoder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		makeInputs func(*testing.T) ([]string, string)
		mutate     func(*testing.T, []string, string) []string
		want       error
	}{
		{name: "portrait", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 3, 2) }, mutate: func(t *testing.T, in []string, root string) []string {
			story := filepath.Join(root, "storyboard.json")
			b, err := os.ReadFile(story)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(story, bytes.Replace(b, []byte(`"16:9"`), []byte(`"9:16"`), 1), 0o600); err != nil {
				t.Fatal(err)
			}
			return in
		}, want: errStoryboardAspect},
		{name: "portrait media", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 3, 2) }, mutate: func(t *testing.T, in []string, root string) []string {
			f, err := os.Create(in[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 90, 160))); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			return in
		}, want: errStoryboardAspect},
		{name: "missing media", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 3, 2) }, mutate: func(t *testing.T, in []string, root string) []string { return append([]string(nil), in[1:]...) }, want: errStoryboardMediaMissing},
		{name: "oversize image", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 3, 2) }, mutate: func(t *testing.T, in []string, root string) []string {
			f, err := os.OpenFile(in[0], os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(storyboardMaxImageBytes + 1); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			return in
		}, want: errStoryboardImageSize},
		{name: "too many frames", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 2, 33) }, mutate: func(t *testing.T, in []string, root string) []string { return in }, want: errStoryboardFrames},
		{name: "unreferenced extra input", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			extra := filepath.Join(root, "extra.txt")
			if err := os.WriteFile(extra, []byte("unreferenced"), 0o600); err != nil {
				t.Fatal(err)
			}
			return append(in, extra)
		}, want: errStoryboardInput},
		{name: "traversal-shaped media name", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			rewriteStoryboardDocument(t, root, func(s *storyboardDocument) { s.Beats[0].Frames[0].Media = "media/../frame-00-00.png" })
			return in
		}, want: errStoryboardInput},
		{name: "non-contiguous timings", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 2, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			rewriteStoryboardTimings(t, root, func(s *storyboardTimings) { s.Beats[1].StartMS = 5000 })
			return in
		}, want: errStoryboardInput},
		{name: "beat window too short", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 2) }, mutate: func(t *testing.T, in []string, root string) []string {
			rewriteStoryboardTimings(t, root, func(s *storyboardTimings) { s.Beats[0].EndMS = 1000 })
			return in
		}, want: errStoryboardInput},
		{name: "corrupt image", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			if err := os.WriteFile(in[0], []byte(strings.Repeat("not an image", 8)), 0o600); err != nil {
				t.Fatal(err)
			}
			return in
		}, want: errStoryboardImageInvalid},
		{name: "undersize image", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			if err := os.Truncate(in[0], 16); err != nil {
				t.Fatal(err)
			}
			return in
		}, want: errStoryboardImageInvalid},
		{name: "mismatched image type", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			f, err := os.Create(in[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, 160, 90)), nil); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			return in
		}, want: errStoryboardImageInvalid},
		{name: "caption C1 control", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			rewriteStoryboardDocument(t, root, func(s *storyboardDocument) { s.Beats[0].Frames[0].Caption = "caption \u009b control" })
			return in
		}, want: errStoryboardInput},
		{name: "caption bidi override", makeInputs: func(t *testing.T) ([]string, string) { return storyboardFixture(t, 1, 1) }, mutate: func(t *testing.T, in []string, root string) []string {
			rewriteStoryboardDocument(t, root, func(s *storyboardDocument) { s.Beats[0].Frames[0].Caption = "caption \u202e control" })
			return in
		}, want: errStoryboardInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, root := tc.makeInputs(t)
			in = tc.mutate(t, in, root)
			called := false
			deps := storyboardDeps{lookFFmpeg: func() (string, error) { called = true; return "fake", nil }, run: func(context.Context, string, []string) ([]byte, error) { called = true; return nil, nil }}
			_, err := runStoryboardBuiltin(context.Background(), json.RawMessage(`{}`), in, t.TempDir(), deps)
			if !errors.Is(err, tc.want) || called {
				t.Fatalf("error=%v called=%v", err, called)
			}
		})
	}
}

func TestStoryboardBuiltinOutputLimitMeasured(t *testing.T) {
	inputs, _ := storyboardFixture(t, 1, 1)
	outDir := t.TempDir()
	deps := storyboardDeps{lookFFmpeg: func() (string, error) { return "fake", nil }, run: func(context.Context, string, []string) ([]byte, error) {
		return nil, os.WriteFile(filepath.Join(outDir, storyboardOutputName), []byte("12345"), 0o600)
	}}
	_, err := runStoryboardBuiltin(context.Background(), json.RawMessage(`{"max_bytes":4}`), inputs, outDir, deps)
	if !errors.Is(err, errStoryboardOutputSize) || !strings.Contains(err.Error(), "measured_bytes=5") {
		t.Fatalf("error=%v", err)
	}
}

func TestStoryboardBuiltinRejectsInvalidMP4AfterFakeEncode(t *testing.T) {
	inputs, _ := storyboardFixture(t, 1, 1)
	outDir := t.TempDir()
	deps := storyboardDeps{
		lookFFmpeg: func() (string, error) { return "fake", nil },
		run: func(context.Context, string, []string) ([]byte, error) {
			return nil, os.WriteFile(filepath.Join(outDir, storyboardOutputName), []byte("not an MP4"), 0o600)
		},
		verifyMP4: validateVideoComposeMP4,
	}
	if _, err := runStoryboardBuiltin(context.Background(), json.RawMessage(`{}`), inputs, outDir, deps); !errors.Is(err, errStoryboardOutputInvalid) {
		t.Fatalf("invalid output: %v", err)
	}
}

func TestStoryboardClosedSchemaAndRepeatedFrameCap(t *testing.T) {
	for _, raw := range []string{
		`{"version":1,"aspect":"16:9","beats":[{"frames":[{"media":"media/f.png","caption":"one","unknown":true}]}]}`,
		`{"version":1,"aspect":"16:9","ASPECT":"9:16","beats":[{"frames":[{"media":"media/f.png","caption":"one"}]}]}`,
		`{"version":1,"aspect":"16:9","aspect":"9:16","beats":[{"frames":[{"media":"media/f.png","caption":"one"}]}]}`,
	} {
		var story storyboardDocument
		if err := decodeStoryboardJSON([]byte(raw), storyboardSchema, &story); !errors.Is(err, errStoryboardInput) {
			t.Fatalf("invalid document accepted: %v", err)
		}
	}
	inputs, _ := storyboardFixture(t, 2, 33)
	if _, err := planStoryboard(context.Background(), inputs, storyboardDefaultMaxBytes); !errors.Is(err, errStoryboardFrames) {
		t.Fatalf("repeated frame cap: %v", err)
	}
	tooManyPerBeat := storyboardDocument{Version: 1, Aspect: "16:9", Beats: []storyboardBeat{{Frames: make([]storyboardFrame, 65)}}}
	for i := range tooManyPerBeat.Beats[0].Frames {
		tooManyPerBeat.Beats[0].Frames[i] = storyboardFrame{Media: "media/f.png", Caption: "one"}
	}
	raw, err := json.Marshal(tooManyPerBeat)
	if err != nil {
		t.Fatal(err)
	}
	var decoded storyboardDocument
	if err := decodeStoryboardJSON(raw, storyboardSchema, &decoded); !errors.Is(err, errStoryboardInput) {
		t.Fatalf("per-beat frame cap not aligned with docs: %v", err)
	}
}

func TestStoryboardBuiltinWrapsLongCaptions(t *testing.T) {
	caption := strings.TrimSpace(strings.Repeat("one two ten nine ", 10))
	lines := storyboardWrapCaption(caption)
	if len(lines) < 2 {
		t.Fatalf("caption was not wrapped: %v", lines)
	}
	for _, line := range lines {
		if n := len([]rune(line)); n == 0 || n > storyboardCaptionMaxRunes {
			t.Fatalf("line width %d out of range: %q", n, line)
		}
	}
	// Joining on a single space reproduces the caption, so no short word was
	// split at a line break.
	if joined := strings.Join(lines, " "); joined != caption {
		t.Fatalf("word split across lines: %q != %q", joined, caption)
	}
	token := strings.Repeat("z", 150)
	tokenLines := storyboardWrapCaption(token)
	if len(tokenLines) < 4 {
		t.Fatalf("long token not hard-split: %v", tokenLines)
	}
	for _, line := range tokenLines {
		if n := len([]rune(line)); n == 0 || n > storyboardCaptionMaxRunes {
			t.Fatalf("hard-split line width %d out of range", n)
		}
	}
	if joined := strings.Join(tokenLines, ""); joined != token {
		t.Fatalf("hard split lost characters: %q", joined)
	}

	inputs, root := storyboardFixture(t, 1, 1)
	rewriteStoryboardDocument(t, root, func(s *storyboardDocument) { s.Beats[0].Frames[0].Caption = caption })
	plan, err := planStoryboard(context.Background(), inputs, storyboardDefaultMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := plan.Frames[0].Caption, strings.Join(lines, "\n"); got != want {
		t.Fatalf("planned caption = %q, want %q", got, want)
	}
}

func TestStoryboardSanitizesEncoderStderr(t *testing.T) {
	inputs, _ := storyboardFixture(t, 1, 1)
	outDir := t.TempDir()
	deps := storyboardDeps{
		lookFFmpeg: func() (string, error) { return "fake", nil },
		run: func(context.Context, string, []string) ([]byte, error) {
			return []byte("boom \u009b31m \u202e \u2028 end\n"), errors.New("exit status 1")
		},
	}
	_, err := runStoryboardBuiltin(context.Background(), json.RawMessage(`{}`), inputs, outDir, deps)
	if err == nil {
		t.Fatal("expected the encoder failure to surface")
	}
	for _, bad := range []string{"\u009b", "\u202e", "\u2028"} {
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("error retained %q: %q", bad, err.Error())
		}
	}
	if !strings.Contains(err.Error(), "boom 31m") || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("error lost the diagnostic: %q", err.Error())
	}

	longInputs, _ := storyboardFixture(t, 1, 1)
	longDeps := deps
	longDeps.run = func(context.Context, string, []string) ([]byte, error) {
		return []byte(strings.Repeat("a", 4096) + "TAIL"), errors.New("exit status 1")
	}
	_, longErr := runStoryboardBuiltin(context.Background(), json.RawMessage(`{}`), longInputs, t.TempDir(), longDeps)
	if longErr == nil {
		t.Fatal("expected the encoder failure to surface")
	}
	if !strings.HasSuffix(longErr.Error(), "TAIL") {
		t.Fatalf("error lost the stderr tail: %q", longErr.Error())
	}
	stderrPart := longErr.Error()
	if i := strings.LastIndex(stderrPart, "stderr="); i >= 0 {
		stderrPart = stderrPart[i+len("stderr="):]
	} else {
		t.Fatalf("error has no stderr= portion: %q", longErr.Error())
	}
	if len(stderrPart) > storyboardMaxStderrTail {
		t.Fatalf("stderr tail not bounded: len=%d", len(stderrPart))
	}
}

func TestStoryboardImageDimensionCap(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, width, height int) string {
		t.Helper()
		path := filepath.Join(dir, name)
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(f, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if err := validateStoryboardImage(write("max-frame.png", 3840, 2160)); err != nil {
		t.Fatalf("3840x2160 must be accepted: %v", err)
	}
	if err := validateStoryboardImage(write("over-cap.png", 4096, 2304)); !errors.Is(err, errStoryboardImageInvalid) {
		t.Fatalf("over-cap dimensions: %v", err)
	}
	if err := validateStoryboardImage(write("portrait.png", 90, 160)); !errors.Is(err, errStoryboardAspect) {
		t.Fatalf("portrait dimensions: %v", err)
	}
}
