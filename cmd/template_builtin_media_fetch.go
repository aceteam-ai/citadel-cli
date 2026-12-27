package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

const mediaFetchBuiltinName = "media-fetch"

type mediaToolsDeps struct {
	look func(string) (string, error)
	run  func(context.Context, string, []string) (videoComposeCommandOutput, error)
}

func liveMediaToolsDeps() mediaToolsDeps {
	return mediaToolsDeps{look: exec.LookPath, run: runVideoComposeCommand}
}

func init() {
	RegisterBuiltinTemplateRunner(mediaFetchBuiltinName, func(ctx context.Context, params json.RawMessage, inputs []string, outDir string) ([]string, error) {
		return runMediaFetchBuiltin(ctx, params, inputs, outDir, liveMediaToolsDeps())
	})
}

func mediaIntParam(m map[string]any, key string, fallback, min, max int) (int, error) {
	v, present := m[key]
	if !present {
		return fallback, nil
	}
	number, ok := v.(json.Number)
	n, err := number.Float64()
	if !ok || err != nil || n < float64(min) || n > float64(max) || n != float64(int(n)) {
		return 0, fmt.Errorf("%s must be an integer in [%d,%d]", key, min, max)
	}
	return int(n), nil
}

func mediaBoolParam(m map[string]any, key string) (bool, error) {
	v, present := m[key]
	if !present {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return b, nil
}

func runMediaFetchBuiltin(ctx context.Context, params json.RawMessage, inputs []string, outDir string, deps mediaToolsDeps) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	m, err := decodeBuiltinParams(params, "url", "max_height", "audio_only", "info_only")
	if err != nil {
		return nil, err
	}
	if len(inputs) != 0 {
		return nil, fmt.Errorf("media-fetch accepts no input files")
	}
	rawURL, ok := m["url"].(string)
	u, err := url.Parse(rawURL)
	if !ok || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("url must be an HTTP(S) URL without credentials")
	}
	height, err := mediaIntParam(m, "max_height", 720, 144, 4320)
	if err != nil {
		return nil, err
	}
	audioOnly, err := mediaBoolParam(m, "audio_only")
	if err != nil {
		return nil, err
	}
	infoOnly, err := mediaBoolParam(m, "info_only")
	if err != nil {
		return nil, err
	}
	ytdlp, err := deps.look("yt-dlp")
	if err != nil {
		return nil, fmt.Errorf("media-fetch requires yt-dlp[default]; see docs/media-tools-requirements.txt")
	}
	node, err := deps.look("node")
	if err != nil {
		return nil, fmt.Errorf("media-fetch requires Node.js 22 or newer for yt-dlp challenges")
	}
	// Ignore host configuration and plugins, never accept exec/postprocessor
	// arguments from params, and terminate options before the untrusted URL.
	args := []string{"--ignore-config", "--no-plugin-dirs", "--no-cache-dir", "--no-playlist", "--playlist-items", "1", "--no-progress", "--no-js-runtimes", "--js-runtimes", "node:" + node,
		"--print", "%(.{title,uploader,description,duration,chapters,language,categories,tags})j"}
	outputs := []string{"info.json"}
	var ffmpeg string
	if infoOnly {
		args = append(args, "--skip-download")
	} else {
		ffmpeg, err = deps.look("ffmpeg")
		if err != nil {
			return nil, fmt.Errorf("media-fetch requires ffmpeg")
		}
		args = append(args, "--no-simulate", "--ffmpeg-location", filepath.Dir(ffmpeg), "--max-filesize", "2G", "--socket-timeout", "20", "--retries", "3", "--concurrent-fragments", "4")
		if audioOnly {
			args = append(args, "-f", "ba[ext=m4a]/ba", "--extract-audio", "--audio-format", "m4a", "-o", filepath.Join(outDir, "audio.%(ext)s"))
			outputs = append(outputs, "audio.m4a")
		} else {
			format := "bv[ext=mp4][height<=" + strconv.Itoa(height) + "]+ba[ext=m4a]/b[ext=mp4][height<=" + strconv.Itoa(height) + "]"
			args = append(args, "-f", format, "--merge-output-format", "mp4", "-o", filepath.Join(outDir, "video.%(ext)s"))
			outputs = append(outputs, "video.mp4", "audio.m4a")
		}
	}
	for _, name := range outputs {
		if err := removeStaleBuiltinOutput(filepath.Join(outDir, name)); err != nil {
			return nil, err
		}
	}
	args = append(args, "--", rawURL)
	result, err := deps.run(ctx, ytdlp, args)
	if err != nil {
		return nil, fmt.Errorf("yt-dlp failed: %w", err)
	}
	// Keep only public descriptive metadata, never transport URLs, headers or
	// cookies from yt-dlp's full info object.
	var info map[string]json.RawMessage
	if err := json.Unmarshal(result.stdout, &info); err != nil || info == nil {
		return nil, fmt.Errorf("yt-dlp returned invalid metadata")
	}
	public := make(map[string]json.RawMessage)
	for _, key := range []string{"title", "uploader", "description", "duration", "chapters", "language", "categories", "tags"} {
		if value, ok := info[key]; ok {
			public[key] = value
		}
	}
	raw, err := json.Marshal(public)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "info.json"), raw, 0o600); err != nil {
		return nil, err
	}
	if !infoOnly && !audioOnly {
		if err := validateVideoComposeMP4(filepath.Join(outDir, "video.mp4")); err != nil {
			return nil, fmt.Errorf("download is not a self-contained MP4: %w", err)
		}
		args := []string{"-hide_banner", "-nostdin", "-y"}
		args = append(args, videoComposeMP4InputArgs(filepath.Join(outDir, "video.mp4"))...)
		args = append(args, "-vn", "-map", "0:a:0", "-c:a", "copy", filepath.Join(outDir, "audio.m4a"))
		if _, err := deps.run(ctx, ffmpeg, args); err != nil {
			return nil, fmt.Errorf("extract downloaded audio: %w", err)
		}
	}
	for _, name := range outputs {
		if err := mediaOutputFile(filepath.Join(outDir, name), templateMaxOutputBytes); err != nil {
			return nil, err
		}
	}
	return outputs, nil
}

func mediaOutputFile(path string, max int64) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > max {
		return fmt.Errorf("missing, empty or oversized media output %s", filepath.Base(path))
	}
	return nil
}
