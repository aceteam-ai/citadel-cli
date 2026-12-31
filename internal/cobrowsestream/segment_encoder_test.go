package cobrowsestream

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func requireVideoTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is unavailable", tool)
		}
	}
}

func fakeJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := 0; y < 36; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 7), B: 120, A: 255})
		}
	}
	var b strings.Builder
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return []byte(b.String())
}

func segmentFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "segment.webm"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestSegmentEncoderReportsMissingFFmpeg(t *testing.T) {
	for _, env := range []string{"PATH", "LOCALAPPDATA", "ProgramFiles"} {
		t.Setenv(env, t.TempDir())
	}
	_, err := NewSegmentEncoder(context.Background(), segmentFile(t), time.Second, MaxSegmentBytes)
	if !errors.Is(err, platform.ErrFFmpegNotFound) {
		t.Fatalf("want ErrFFmpegNotFound, got %v", err)
	}
}

func TestSegmentEncoderProducesBoundedVP9(t *testing.T) {
	requireVideoTools(t)
	f := segmentFile(t)
	e, err := NewSegmentEncoder(context.Background(), f, time.Second, MaxSegmentBytes)
	if err != nil {
		t.Fatal(err)
	}
	frame := fakeJPEG(t)
	for range 10 {
		if err := e.WriteJPEG(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.WriteJPEG(frame); err == nil {
		t.Fatal("accepted an eleventh frame beyond the one-second cap")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil || info.Size() == 0 || info.Size() > MaxSegmentBytes {
		t.Fatalf("invalid WebM size: %v, %v", info, err)
	}
	probe := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,width,height,duration", "-of", "json", f.Name())
	output, err := probe.Output()
	if err != nil {
		t.Fatalf("WebM is not playable: %v", err)
	}
	var result struct {
		Streams []struct {
			CodecName string `json:"codec_name"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Streams) != 1 || result.Streams[0].CodecName != "vp9" || result.Streams[0].Width != 64 || result.Streams[0].Height != 36 {
		t.Fatalf("unexpected video stream: %s", output)
	}
}

func TestSegmentEncoderRejectsUnsafeOutputAndClearsFailedClip(t *testing.T) {
	requireVideoTools(t)
	f := segmentFile(t)
	if err := f.Chmod(0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSegmentEncoder(context.Background(), f, time.Second, MaxSegmentBytes); err == nil {
		t.Fatal("accepted a non-private output file")
	}
	if err := f.Chmod(0600); err != nil {
		t.Fatal(err)
	}
	e, err := NewSegmentEncoder(context.Background(), f, time.Second, 128)
	if err != nil {
		t.Fatal(err)
	}
	frame := fakeJPEG(t)
	for range 10 {
		if err := e.WriteJPEG(frame); err != nil {
			break
		}
	}
	if err := e.Close(); err == nil {
		t.Fatal("accepted a clip over the byte limit")
	}
	info, err := f.Stat()
	if err != nil || info.Size() != 0 {
		t.Fatalf("partial clip remains: %v, %v", info, err)
	}
}
