package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"golang.org/x/image/font/gofont/goregular"
)

const (
	storyboardBuiltinName           = "storyboard-render"
	storyboardOutputName            = "storyboard.mp4"
	storyboardDefaultMaxBytes int64 = 48 << 20
	storyboardMaxJSON               = 1 << 20
	storyboardMaxImageBytes         = 16 << 20
	storyboardMaxAudioBytes         = 128 << 20
	storyboardMaxFrames             = 64
	storyboardCaptionMaxRunes       = 45 // fontsize 48 keeps 45 runes inside a 1920-wide lower third
	storyboardMaxImageWidth         = 3840
	storyboardMaxImageHeight        = 2160
	storyboardMaxStderrTail         = 2048 // matches compactCommandOutput so both encoders report the same bound
	storyboardMaxDurationMS         = 600_000
	storyboardEndCardMS             = 2_000
	storyboardFadeMS                = 400
	storyboardFPS                   = 30
	storyboardDisclosure            = "AI-generated video"
)

var (
	errStoryboardInput         = errors.New("storyboard_input_invalid")
	errStoryboardAspect        = errors.New("storyboard_aspect_unsupported")
	errStoryboardFrames        = errors.New("storyboard_frame_limit")
	errStoryboardImageInvalid  = errors.New("storyboard_image_invalid")
	errStoryboardImageSize     = errors.New("storyboard_image_size_exceeded")
	errStoryboardMediaMissing  = errors.New("storyboard_media_missing")
	errStoryboardOutputSize    = errors.New("storyboard_output_size_exceeded")
	errStoryboardOutputInvalid = errors.New("storyboard_output_invalid")
)

const storyboardSchema = `{
 "type":"object","additionalProperties":false,
 "required":["version","aspect","beats"],
 "properties":{
  "version":{"type":"integer","enum":[1]},
  "aspect":{"type":"string","maxLength":16},
  "beats":{"type":"array","minItems":1,"maxItems":32,"items":{
   "type":"object","additionalProperties":false,"required":["frames"],
   "properties":{"frames":{"type":"array","minItems":1,"maxItems":64,"items":{
    "type":"object","additionalProperties":false,"required":["media","caption"],
    "properties":{"media":{"type":"string","minLength":11,"maxLength":128},"caption":{"type":"string","minLength":1,"maxLength":200}}
   }}}
  }}
 }
}`

const storyboardTimingsSchema = `{
 "type":"object","additionalProperties":false,"required":["version","beats"],
 "properties":{"version":{"type":"integer","enum":[1]},"beats":{"type":"array","minItems":1,"maxItems":32,"items":{
  "type":"object","additionalProperties":false,"required":["start_ms","end_ms"],
  "properties":{"start_ms":{"type":"integer","minimum":0,"maximum":600000},"end_ms":{"type":"integer","minimum":1,"maximum":600000}}
 }}}
}`

type storyboardFrame struct {
	Media   string `json:"media"`
	Caption string `json:"caption"`
}
type storyboardBeat struct {
	Frames []storyboardFrame `json:"frames"`
}
type storyboardDocument struct {
	Version int              `json:"version"`
	Aspect  string           `json:"aspect"`
	Beats   []storyboardBeat `json:"beats"`
}
type storyboardWindow struct {
	StartMS int `json:"start_ms"`
	EndMS   int `json:"end_ms"`
}
type storyboardTimings struct {
	Version int                `json:"version"`
	Beats   []storyboardWindow `json:"beats"`
}
type storyboardPlannedFrame struct {
	Path       string
	Caption    string
	StartMS    int
	DurationMS int
}
type storyboardPlan struct {
	Frames     []storyboardPlannedFrame
	Audio      string
	DurationMS int
	MaxBytes   int64
}
type storyboardDeps struct {
	lookFFmpeg func() (string, error)
	run        func(context.Context, string, []string) ([]byte, error)
	verifyMP4  func(string) error
}

var storyboardMediaName = regexp.MustCompile(`^media/[A-Za-z0-9][A-Za-z0-9_.-]*\.(png|jpg|jpeg)$`)

func init() {
	RegisterBuiltinTemplateRunner(storyboardBuiltinName, func(ctx context.Context, params json.RawMessage, inputs []string, outDir string) ([]string, error) {
		return runStoryboardBuiltin(ctx, params, inputs, outDir, liveStoryboardDeps())
	})
}

func liveStoryboardDeps() storyboardDeps {
	return storyboardDeps{
		lookFFmpeg: func() (string, error) { return exec.LookPath("ffmpeg") },
		verifyMP4:  validateVideoComposeMP4,
		run: func(ctx context.Context, binary string, args []string) ([]byte, error) {
			out, err := runVideoComposeCommand(ctx, binary, args)
			return out.stderr, err
		},
	}
}

func runStoryboardBuiltin(ctx context.Context, params json.RawMessage, inputs []string, outDir string, deps storyboardDeps) (outputs []string, retErr error) {
	ctx, cancel := context.WithTimeout(ctx, renderJobWallTimeout)
	defer cancel()
	parsed, err := decodeBuiltinParams(params, "max_bytes")
	if err != nil {
		return nil, err
	}
	maxBytes := storyboardDefaultMaxBytes
	if value, present := parsed["max_bytes"]; present {
		n, ok := value.(json.Number)
		if !ok {
			return nil, errStoryboardInput
		}
		maxBytes, err = n.Int64()
		if err != nil || maxBytes < 1 || maxBytes > storyboardDefaultMaxBytes {
			return nil, errStoryboardInput
		}
	}
	plan, err := planStoryboard(ctx, inputs, maxBytes)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ffmpeg, err := deps.lookFFmpeg()
	if err != nil {
		return nil, errors.New("storyboard_ffmpeg_unavailable")
	}
	scratch, err := os.MkdirTemp(outDir, ".storyboard-")
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(scratch)) }()
	fontPath := filepath.Join(scratch, "font.ttf")
	if err := os.WriteFile(fontPath, goregular.TTF, 0o600); err != nil {
		return nil, err
	}
	captionPaths := make([]string, len(plan.Frames))
	for i, frame := range plan.Frames {
		captionPaths[i] = filepath.Join(scratch, fmt.Sprintf("caption-%02d.txt", i))
		if err := os.WriteFile(captionPaths[i], []byte(frame.Caption), 0o600); err != nil {
			return nil, err
		}
	}
	endCardPath := filepath.Join(scratch, "end-card.txt")
	if err := os.WriteFile(endCardPath, []byte(storyboardDisclosure), 0o600); err != nil {
		return nil, err
	}
	graphPath := filepath.Join(scratch, "filter.txt")
	if err := os.WriteFile(graphPath, []byte(storyboardFilterGraph(plan, captionPaths, fontPath, endCardPath)), 0o600); err != nil {
		return nil, err
	}
	output := filepath.Join(outDir, storyboardOutputName)
	if err := removeStaleBuiltinOutput(output); err != nil {
		return nil, err
	}
	args := storyboardFFmpegArgs(plan, graphPath, output)
	stderrOut, err := deps.run(ctx, ffmpeg, args)
	if err != nil {
		if tail := storyboardSanitizeStderr(stderrOut); tail != "" {
			return nil, fmt.Errorf("storyboard_encode_failed: %w: stderr=%s", err, tail)
		}
		return nil, fmt.Errorf("storyboard_encode_failed: %w", err)
	}
	info, err := os.Lstat(output)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("storyboard_output_missing")
	}
	// -fs can stop at the ceiling before a complete trailer is written. Treat
	// touching the ceiling as oversized even when the measured size equals it.
	if info.Size() >= plan.MaxBytes {
		return nil, fmt.Errorf("%w: measured_bytes=%d limit_bytes=%d", errStoryboardOutputSize, info.Size(), plan.MaxBytes)
	}
	if deps.verifyMP4 == nil || deps.verifyMP4(output) != nil {
		return nil, errStoryboardOutputInvalid
	}
	return []string{storyboardOutputName}, nil
}

func readStoryboardFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > limit {
		return nil, errStoryboardInput
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errStoryboardInput
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errStoryboardInput
	}
	return data, nil
}

func decodeStoryboardJSON(raw []byte, schemaText string, out any) error {
	v, err := jobs.DecodeTemplateJSON(raw)
	if err != nil {
		return errStoryboardInput
	}
	schema, err := jsonschema.CompileString("storyboard.json", schemaText)
	if err != nil {
		return err
	}
	if err := schema.Validate(v); err != nil {
		return errStoryboardInput
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errStoryboardInput
	}
	return nil
}

func planStoryboard(ctx context.Context, inputs []string, maxBytes int64) (storyboardPlan, error) {
	var plan storyboardPlan
	plan.MaxBytes = maxBytes
	if err := ctx.Err(); err != nil {
		return plan, err
	}
	if len(inputs) < 4 {
		return plan, errStoryboardInput
	}
	if len(inputs) > storyboardMaxFrames+3 {
		return plan, errStoryboardFrames
	}
	var root string
	for _, path := range inputs {
		if filepath.Base(path) == "storyboard.json" {
			root = filepath.Dir(path)
			break
		}
	}
	if root == "" {
		return plan, errStoryboardInput
	}
	files := make(map[string]string, len(inputs))
	for _, path := range inputs {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return plan, errStoryboardInput
		}
		rel = filepath.ToSlash(rel)
		if files[rel] != "" {
			return plan, errStoryboardInput
		}
		files[rel] = path
	}
	if files["timings.json"] == "" || files["narration.wav"] == "" {
		return plan, errStoryboardInput
	}
	storyRaw, err := readStoryboardFile(files["storyboard.json"], storyboardMaxJSON)
	if err != nil {
		return plan, err
	}
	timingRaw, err := readStoryboardFile(files["timings.json"], storyboardMaxJSON)
	if err != nil {
		return plan, err
	}
	var story storyboardDocument
	var timings storyboardTimings
	if err := decodeStoryboardJSON(storyRaw, storyboardSchema, &story); err != nil {
		return plan, err
	}
	if story.Aspect != "16:9" {
		return plan, errStoryboardAspect
	}
	if err := decodeStoryboardJSON(timingRaw, storyboardTimingsSchema, &timings); err != nil {
		return plan, err
	}
	if len(story.Beats) != len(timings.Beats) {
		return plan, errStoryboardInput
	}
	frameCount := 0
	for _, beat := range story.Beats {
		frameCount += len(beat.Frames)
		if frameCount > storyboardMaxFrames {
			return plan, errStoryboardFrames
		}
	}
	audioInfo, err := os.Lstat(files["narration.wav"])
	if err != nil || !audioInfo.Mode().IsRegular() || audioInfo.Size() < 44 || audioInfo.Size() > storyboardMaxAudioBytes {
		return plan, errStoryboardInput
	}
	audio, err := os.Open(files["narration.wav"])
	if err != nil {
		return plan, errStoryboardInput
	}
	var waveHeader [12]byte
	_, readErr := io.ReadFull(audio, waveHeader[:])
	closeErr := audio.Close()
	if readErr != nil || closeErr != nil || string(waveHeader[:4]) != "RIFF" || string(waveHeader[8:]) != "WAVE" {
		return plan, errStoryboardInput
	}
	plan.Audio = files["narration.wav"]
	used := map[string]bool{"storyboard.json": true, "timings.json": true, "narration.wav": true}
	previousEnd := 0
	for i, beat := range story.Beats {
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		window := timings.Beats[i]
		if window.StartMS != previousEnd || window.EndMS <= window.StartMS || window.EndMS > storyboardMaxDurationMS {
			return plan, errStoryboardInput
		}
		span := window.EndMS - window.StartMS
		if span/len(beat.Frames) < 800 {
			return plan, errStoryboardInput
		}
		for j, frame := range beat.Frames {
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			if len(plan.Frames) >= storyboardMaxFrames {
				return plan, errStoryboardFrames
			}
			if !storyboardMediaName.MatchString(frame.Media) || strings.Contains(frame.Media, "..") || strings.TrimSpace(frame.Caption) == "" || storyboardHasControlRune(frame.Caption) {
				return plan, errStoryboardInput
			}
			path := files[frame.Media]
			if path == "" {
				return plan, errStoryboardMediaMissing
			}
			if err := validateStoryboardImage(path); err != nil {
				return plan, err
			}
			start := window.StartMS + span*j/len(beat.Frames)
			end := window.StartMS + span*(j+1)/len(beat.Frames)
			plan.Frames = append(plan.Frames, storyboardPlannedFrame{Path: path, Caption: strings.Join(storyboardWrapCaption(frame.Caption), "\n"), StartMS: start, DurationMS: end - start})
			used[frame.Media] = true
		}
		previousEnd = window.EndMS
	}
	for rel := range files {
		if !used[rel] {
			return plan, errStoryboardInput
		}
	}
	plan.DurationMS = previousEnd
	return plan, nil
}

func validateStoryboardImage(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return errStoryboardInput
	}
	if info.Size() > storyboardMaxImageBytes {
		return errStoryboardImageSize
	}
	if info.Size() < 32 {
		return errStoryboardImageInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return errStoryboardInput
	}
	config, format, decodeErr := image.DecodeConfig(io.LimitReader(f, storyboardMaxImageBytes))
	closeErr := f.Close()
	ext := strings.ToLower(filepath.Ext(path))
	if decodeErr != nil || closeErr != nil || !((format == "png" && ext == ".png") || (format == "jpeg" && (ext == ".jpg" || ext == ".jpeg"))) {
		return errStoryboardImageInvalid
	}
	if config.Width > storyboardMaxImageWidth || config.Height > storyboardMaxImageHeight {
		return errStoryboardImageInvalid
	}
	if config.Width < 16 || config.Height < 9 || int64(config.Width)*9 != int64(config.Height)*16 {
		return errStoryboardAspect
	}
	return nil
}

func storyboardControlRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func storyboardHasControlRune(s string) bool {
	for _, r := range s {
		if storyboardControlRune(r) {
			return true
		}
	}
	return false
}

// storyboardWrapCaption breaks at the last word boundary that fits, so a line
// never exceeds the width and short words are never split. Only a token longer
// than the whole line is hard-split.
func storyboardWrapCaption(caption string) []string {
	words := strings.Fields(caption)
	var lines []string
	current := ""
	for _, word := range words {
		runes := []rune(word)
		for len(runes) > storyboardCaptionMaxRunes {
			if current != "" {
				lines = append(lines, current)
				current = ""
			}
			lines = append(lines, string(runes[:storyboardCaptionMaxRunes]))
			runes = runes[storyboardCaptionMaxRunes:]
		}
		word = string(runes)
		if word == "" {
			continue
		}
		if current == "" {
			current = word
			continue
		}
		if len([]rune(current))+1+len([]rune(word)) <= storyboardCaptionMaxRunes {
			current += " " + word
			continue
		}
		lines = append(lines, current)
		current = word
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

// storyboardSanitizeStderr keeps the bounded tail of encoder output and removes
// anything that is not printable after flattening newlines and tabs to spaces.
func storyboardSanitizeStderr(raw []byte) string {
	if len(raw) > storyboardMaxStderrTail {
		raw = raw[len(raw)-storyboardMaxStderrTail:]
	}
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(string(raw), "") {
		switch r {
		case '\n', '\r', '\t':
			b.WriteRune(' ')
		default:
			if unicode.IsPrint(r) {
				b.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func storyboardSeconds(ms int) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64) }

func storyboardEscapeFilterPath(path string) string {
	return strings.NewReplacer(`\`, `\\`, `:`, `\:`, `'`, `\'`, `,`, `\,`, `;`, `\;`, `[`, `\[`, `]`, `\]`).Replace(path)
}

func storyboardFilterGraph(plan storyboardPlan, captions []string, font, endCard string) string {
	var b strings.Builder
	for i, frame := range plan.Frames {
		clipMS := frame.DurationMS
		if i < len(plan.Frames)-1 {
			clipMS += storyboardFadeMS
		}
		frames := (clipMS*storyboardFPS + 999) / 1000
		if frames < 2 {
			frames = 2
		}
		fmt.Fprintf(&b, "[%d:v]scale=1920:1080,zoompan=z='min(1.06,1+0.06*on/%d)':x='(iw-iw/zoom)/2':y='(ih-ih/zoom)/2':d=1:s=1920x1080:fps=30,trim=duration=%s,setpts=PTS-STARTPTS,format=yuv420p,setsar=1,settb=AVTB,drawtext=fontfile='%s':textfile='%s':expansion=none:fontsize=48:fontcolor=white:box=1:boxcolor=black@0.65:boxborderw=18:x=80:y=h-120-text_h[v%d];\n", i, frames-1, storyboardSeconds(clipMS), storyboardEscapeFilterPath(font), storyboardEscapeFilterPath(captions[i]), i)
	}
	current := "v0"
	for i := 1; i < len(plan.Frames); i++ {
		next := fmt.Sprintf("x%d", i)
		fmt.Fprintf(&b, "[%s][v%d]xfade=transition=fade:duration=0.400:offset=%s[%s];\n", current, i, storyboardSeconds(plan.Frames[i].StartMS), next)
		current = next
	}
	fmt.Fprintf(&b, "color=c=black:s=1920x1080:r=30:d=2,format=yuv420p,setsar=1,settb=AVTB,drawtext=fontfile='%s':textfile='%s':expansion=none:fontsize=54:fontcolor=white:x=(w-text_w)/2:y=(h-text_h)/2[end];\n", storyboardEscapeFilterPath(font), storyboardEscapeFilterPath(endCard))
	fmt.Fprintf(&b, "[%s][end]concat=n=2:v=1:a=0,format=yuv420p[vout];\n", current)
	fmt.Fprintf(&b, "[%d:a]aresample=48000,loudnorm=I=-14:TP=-2:LRA=11,apad,atrim=duration=%s,asetpts=PTS-STARTPTS[aout]", len(plan.Frames), storyboardSeconds(plan.DurationMS+storyboardEndCardMS))
	return b.String()
}

func storyboardFFmpegArgs(plan storyboardPlan, graph, output string) []string {
	args := []string{"-hide_banner", "-nostdin", "-y"}
	for i, frame := range plan.Frames {
		duration := frame.DurationMS
		if i < len(plan.Frames)-1 {
			duration += storyboardFadeMS
		}
		codec := "png"
		if strings.HasSuffix(frame.Path, ".jpg") || strings.HasSuffix(frame.Path, ".jpeg") {
			codec = "mjpeg"
		}
		args = append(args, "-protocol_whitelist", "file", "-f", "image2", "-pattern_type", "none", "-loop", "1", "-framerate", "30", "-t", storyboardSeconds(duration), "-c:v", codec, "-i", frame.Path)
	}
	args = append(args, "-protocol_whitelist", "file", "-f", "wav", "-i", plan.Audio, "-filter_complex_script", graph, "-map", "[vout]", "-map", "[aout]", "-c:v", "libx264", "-preset", "medium", "-crf", "20", "-pix_fmt", "yuv420p", "-r", "30", "-c:a", "aac", "-b:a", "160k", "-ar", "48000", "-ac", "2", "-map_metadata", "-1", "-metadata", "creation_time=1970-01-01T00:00:00Z", "-movflags", "+faststart", "-fs", strconv.FormatInt(plan.MaxBytes, 10), "-t", storyboardSeconds(plan.DurationMS+storyboardEndCardMS), output)
	return args
}
