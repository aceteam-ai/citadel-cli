package platform

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func TestClampThumbnailBounds(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 1200, 700))
	for y := 0; y < 700; y++ {
		for x := 0; x < 1200; x++ {
			v := uint8((x*73 + y*127 + x*y) % 256)
			src.Set(x, y, color.RGBA{v, v ^ 0x9d, v ^ 0x5a, 255})
		}
	}
	var input bytes.Buffer
	if err := jpeg.Encode(&input, src, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	out, err := clampThumbnail(input.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(out) >= thumbnailMaxBytes {
		t.Fatalf("thumbnail size = %d, want under %d", len(out), thumbnailMaxBytes)
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || config.Width > thumbnailMaxWidth {
		t.Fatalf("thumbnail width = %d, err=%v", config.Width, err)
	}
}

func TestThumbnailDoesNotResetIdleClock(t *testing.T) {
	m, st, _ := startSessionOnFakeCDP(t)
	if _, active := m.LastActionAt(st.ID); active {
		t.Fatal("new session already marked active")
	}
	// The fake CDP may return a PNG, which this JPEG path rejects. The read
	// must leave the idle clock unchanged on success and on failure.
	_, _, _ = m.ThumbnailTarget(st.ID, "")
	if _, active := m.LastActionAt(st.ID); active {
		t.Fatal("thumbnail read reset the idle clock")
	}
}
