package photoimport

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func syntheticJPEG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 30), uint8(y * 30), uint8((x + y) * 10), 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 100}); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func putEntry(b []byte, offset int, tag, typ uint16, count, value uint32) {
	binary.LittleEndian.PutUint16(b[offset:], tag)
	binary.LittleEndian.PutUint16(b[offset+2:], typ)
	binary.LittleEndian.PutUint32(b[offset+4:], count)
	binary.LittleEndian.PutUint32(b[offset+8:], value)
}

// rawFixture has a small IFD0 JPEG and a larger SubIFD JPEG. All bytes are
// generated in memory, with no camera file in the test tree.
func rawFixture(orientation int) []byte {
	small, large := syntheticJPEG(4, 6), syntheticJPEG(8, 12)
	const root, child, captureAt, smallAt, largeAt = 8, 96, 160, 256, 2048
	b := make([]byte, largeAt+len(large))
	copy(b, "II")
	binary.LittleEndian.PutUint16(b[2:], 42)
	binary.LittleEndian.PutUint32(b[4:], root)
	binary.LittleEndian.PutUint16(b[root:], 5)
	putEntry(b, root+2, 0x0112, 3, 1, uint32(orientation))
	putEntry(b, root+14, 0x014a, 4, 1, child)
	putEntry(b, root+26, 0x0201, 4, 1, smallAt)
	putEntry(b, root+38, 0x0202, 4, 1, uint32(len(small)))
	putEntry(b, root+50, 0x0132, 2, 20, captureAt)
	copy(b[captureAt:], "2026:12:25 12:34:56\x00")
	binary.LittleEndian.PutUint16(b[child:], 2)
	putEntry(b, child+2, 0x0201, 4, 1, largeAt)
	putEntry(b, child+14, 0x0202, 4, 1, uint32(len(large)))
	copy(b[smallAt:], small)
	copy(b[largeAt:], large)
	return b
}

func TestRAWPreviewAndManifest(t *testing.T) {
	for _, ext := range []string{".nef", ".cr2", ".arw", ".dng"} {
		t.Run(ext, func(t *testing.T) {
			source := rawFixture(6)
			entry, out, err := Render(bytes.NewReader(source), int64(len(source)), ext, 8)
			if err != nil {
				t.Fatal(err)
			}
			if entry.Width != 8 || entry.Height != 5 || entry.OrientationApplied != 6 || entry.CaptureTime != "2026:12:25 12:34:56" {
				t.Fatalf("wrong preview or orientation: %+v", entry)
			}
			if bytes.Contains(out, []byte("Exif")) {
				t.Fatal("output retained EXIF")
			}
			digest := sha256.Sum256(out)
			if entry.Bytes != len(out) || entry.SHA256 != hex.EncodeToString(digest[:]) {
				t.Fatal("manifest digest or length differs")
			}
		})
	}
}

func TestOrientationMapsAllEight(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 2, 3))
	for y := 0; y < 3; y++ {
		for x := 0; x < 2; x++ {
			src.SetRGBA(x, y, color.RGBA{uint8(1 + x + 2*y), 0, 0, 255})
		}
	}
	wants := [][][]uint8{
		{{1, 2}, {3, 4}, {5, 6}},
		{{2, 1}, {4, 3}, {6, 5}},
		{{6, 5}, {4, 3}, {2, 1}},
		{{5, 6}, {3, 4}, {1, 2}},
		{{1, 3, 5}, {2, 4, 6}},
		{{5, 3, 1}, {6, 4, 2}},
		{{6, 4, 2}, {5, 3, 1}},
		{{2, 4, 6}, {1, 3, 5}},
	}
	for i, want := range wants {
		got := orient(src, i+1)
		if got.Bounds().Dy() != len(want) || got.Bounds().Dx() != len(want[0]) {
			t.Fatalf("orientation %d bounds: %v", i+1, got.Bounds())
		}
		for y, row := range want {
			for x, value := range row {
				r, _, _, _ := got.At(x, y).RGBA()
				if uint8(r>>8) != value {
					t.Fatalf("orientation %d at %d,%d = %d, want %d", i+1, x, y, r>>8, value)
				}
			}
		}
	}
}

func TestDirectJPEGEXIFAndNoMetadata(t *testing.T) {
	jpegData := syntheticJPEG(8, 12)
	// An EXIF APP1 segment with a little-endian orientation tag.
	tiff := make([]byte, 8+2+12+4)
	copy(tiff, "II")
	binary.LittleEndian.PutUint16(tiff[2:], 42)
	binary.LittleEndian.PutUint32(tiff[4:], 8)
	binary.LittleEndian.PutUint16(tiff[8:], 1)
	putEntry(tiff, 10, 0x0112, 3, 1, 8)
	segment := append([]byte("Exif\x00\x00"), tiff...)
	withEXIF := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(segment) + 2)}, segment...)
	withEXIF = append(withEXIF, jpegData[2:]...)
	entry, rendered, err := Render(bytes.NewReader(withEXIF), int64(len(withEXIF)), ".jpeg", 12)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Width != 12 || entry.Height != 8 || entry.OrientationApplied != 8 {
		t.Fatalf("orientation not applied: %+v", entry)
	}
	if bytes.Contains(rendered, []byte("Exif")) {
		t.Fatal("output retained source metadata")
	}
}

func TestBoundsAndUnsupported(t *testing.T) {
	valid := rawFixture(1)
	for name, mutate := range map[string]func([]byte) []byte{
		"truncated":        func(b []byte) []byte { return b[:12] },
		"ifd_loop":         func(b []byte) []byte { binary.LittleEndian.PutUint32(b[8+14+8:], 8); return b },
		"hostile_offset":   func(b []byte) []byte { binary.LittleEndian.PutUint32(b[96+2+8:], 0xffffffff); return b },
		"too_many_entries": func(b []byte) []byte { binary.LittleEndian.PutUint16(b[8:], 257); return b },
		"subifd_count_cap": func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[8+14+4:], maxSubIFDs+1)
			return b
		},
		"raw_jpeg_byte_cap": func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[96+14+8:], maxJPEGBytes+1)
			return b
		},
		"pixel_area_cap": func(b []byte) []byte {
			const largeAt = 2048
			sof := bytes.Index(b[largeAt:], []byte{0xff, 0xc0})
			if sof < 0 {
				t.Fatal("synthetic JPEG has no SOF0 marker")
			}
			binary.BigEndian.PutUint16(b[largeAt+sof+5:], 10001)
			binary.BigEndian.PutUint16(b[largeAt+sof+7:], 10000)
			return b
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := mutate(bytes.Clone(valid))
			_, _, err := Render(bytes.NewReader(b), int64(len(b)), ".dng", 4)
			if !errors.Is(err, ErrInvalidImage) {
				t.Fatalf("got %v, want invalid image", err)
			}
		})
	}
	jpegData := syntheticJPEG(4, 6)
	_, _, err := Render(bytes.NewReader(jpegData), maxJPEGBytes+1, ".jpg", 4)
	if !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("direct JPEG byte cap: got %v, want invalid image", err)
	}
	_, _, err = Render(bytes.NewReader(valid), int64(len(valid)), ".dng", 100)
	if !errors.Is(err, ErrNoPreview) {
		t.Fatalf("got %v, want no preview", err)
	}
	_, _, err = Render(bytes.NewReader(valid), int64(len(valid)), ".heic", 4)
	if !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("got %v, want unsupported", err)
	}
}

func TestTIFFNextIFDAndIFDPointer(t *testing.T) {
	for name, mutate := range map[string]func([]byte){
		"next_ifd": func(b []byte) {
			binary.LittleEndian.PutUint16(b[8+14:], 0x9999)
			binary.LittleEndian.PutUint32(b[8+2+5*12:], 96)
		},
		"ifd_pointer": func(b []byte) {
			binary.LittleEndian.PutUint16(b[8+14+2:], 13)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := rawFixture(1)
			mutate(b)
			entry, _, err := Render(bytes.NewReader(b), int64(len(b)), ".cr2", 12)
			if err != nil {
				t.Fatal(err)
			}
			if entry.Width != 8 || entry.Height != 12 {
				t.Fatalf("selected wrong preview: %+v", entry)
			}
		})
	}
}
