package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	videoFramesBuiltinName = "video-frames"
	videoFramesMaxTimes    = 32
	videoFramesMaxOutputs  = videoFramesMaxTimes*3 + 1
	videoFramesMaxJPEG     = 512 << 10
)

type videoFrameCandidate struct {
	Offset  float64 `json:"offset"`
	DataURI string  `json:"data_uri"`
}

func init() {
	RegisterBuiltinTemplateRunner(videoFramesBuiltinName, func(ctx context.Context, params json.RawMessage, inputs []string, outDir string) ([]string, error) {
		return runVideoFramesBuiltin(ctx, params, inputs, outDir, liveMediaToolsDeps())
	})
}

func runVideoFramesBuiltin(ctx context.Context, params json.RawMessage, inputs []string, outDir string, deps mediaToolsDeps) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m, err := decodeBuiltinParams(params, "timestamps", "candidates_per_t", "width", "jpeg_quality")
	if err != nil {
		return nil, err
	}
	if len(inputs) != 1 {
		return nil, fmt.Errorf("video-frames requires exactly one staged video input")
	}
	times, ok := m["timestamps"].([]any)
	if !ok || len(times) == 0 || len(times) > videoFramesMaxTimes {
		return nil, fmt.Errorf("timestamps must contain 1 to %d seconds values", videoFramesMaxTimes)
	}
	seen := map[float64]bool{}
	seconds := make([]float64, 0, len(times))
	for _, v := range times {
		number, ok := v.(json.Number)
		t, err := number.Float64()
		if !ok || err != nil || math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > 86400 || seen[t] {
			return nil, fmt.Errorf("timestamps must be unique finite seconds in [0,86400]")
		}
		seen[t] = true
		seconds = append(seconds, t)
	}
	count, err := mediaIntParam(m, "candidates_per_t", 3, 1, 3)
	if err != nil {
		return nil, err
	}
	width, err := mediaIntParam(m, "width", 640, 64, 1920)
	if err != nil {
		return nil, err
	}
	quality, err := mediaIntParam(m, "jpeg_quality", 4, 2, 31)
	if err != nil {
		return nil, err
	}
	// Inputs arrive as private workspace snapshots. Refuse manifests and media
	// with external references before invoking a demuxer; no network protocols.
	if err := validateVideoComposeMP4(inputs[0]); err != nil {
		return nil, fmt.Errorf("video-frames requires self-contained MP4: %w", err)
	}
	ffmpeg, err := deps.look("ffmpeg")
	if err != nil {
		return nil, fmt.Errorf("video-frames requires ffmpeg")
	}
	offsets := []float64{0}
	if count == 2 {
		offsets = []float64{-2, 0}
	} else if count == 3 {
		offsets = []float64{-2, 0, 3}
	}
	frames := make(map[string][]videoFrameCandidate, len(times))
	outputs := []string{"frames.json"}
	for i, t := range seconds {
		key := strconv.FormatFloat(t, 'f', -1, 64)
		for j, offset := range offsets {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			at := math.Max(0, t+offset)
			name := fmt.Sprintf("frame-%02d-%d.jpg", i, j)
			path := filepath.Join(outDir, name)
			if err := removeStaleBuiltinOutput(path); err != nil {
				return nil, err
			}
			args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-ss", strconv.FormatFloat(at, 'f', -1, 64)}
			args = append(args, videoComposeMP4InputArgs(inputs[0])...)
			args = append(args, "-map", "0:v:0", "-frames:v", "1", "-an", "-sn", "-dn", "-vf", fmt.Sprintf("scale=%d:2160:force_original_aspect_ratio=decrease", width), "-q:v", strconv.Itoa(quality), "-threads", "1", "-f", "image2", "-update", "1", path)
			if _, err := deps.run(ctx, ffmpeg, args); err != nil {
				return nil, fmt.Errorf("extract frame at %s: %w", key, err)
			}
			if err := mediaOutputFile(path, videoFramesMaxJPEG); err != nil {
				return nil, err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
			if err != nil || cfg.Width > width || cfg.Height > 2160 {
				return nil, fmt.Errorf("invalid extracted JPEG")
			}
			frames[key] = append(frames[key], videoFrameCandidate{Offset: at - t, DataURI: "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(raw)})
			outputs = append(outputs, name)
		}
	}
	raw, err := json.Marshal(frames)
	if err != nil {
		return nil, err
	}
	if err := removeStaleBuiltinOutput(filepath.Join(outDir, "frames.json")); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "frames.json"), raw, 0o600); err != nil {
		return nil, err
	}
	return outputs, nil
}
