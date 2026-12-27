// Package photoimport renders bounded JPEG previews from JPEG and TIFF RAW files.
package photoimport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/image/draw"
)

const (
	maxJPEGBytes = 128 << 20
	maxPixels    = 100_000_000
)

var (
	ErrUnsupportedFormat = errors.New("unsupported_format")
	ErrNoPreview         = errors.New("no_full_size_preview")
	ErrInvalidImage      = errors.New("invalid_image")
)

// ManifestEntry describes a rendered JPEG without recording source paths.
type ManifestEntry struct {
	SourceName         string `json:"source_name"`
	OutputName         string `json:"output_name"`
	Width              int    `json:"width"`
	Height             int    `json:"height"`
	Bytes              int    `json:"bytes"`
	SHA256             string `json:"sha256"`
	OrientationApplied int    `json:"orientation_applied"`
	CaptureTime        string `json:"capture_time,omitempty"`
}

// ConvertFile writes a metadata-free JPEG and a JSON manifest entry beside it.
// An empty target edge uses half the source rendition's long edge.
func ConvertFile(sourcePath, outputPath string, targetLongEdge int) (ManifestEntry, error) {
	var entry ManifestEntry
	f, err := os.Open(sourcePath)
	if err != nil {
		return entry, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return entry, err
	}
	if !stat.Mode().IsRegular() {
		return entry, ErrInvalidImage
	}
	entry, rendered, err := Render(f, stat.Size(), filepath.Ext(sourcePath), targetLongEdge)
	if err != nil {
		return entry, err
	}
	entry.SourceName, entry.OutputName = filepath.Base(sourcePath), filepath.Base(outputPath)
	manifest, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return entry, err
	}
	manifest = append(manifest, '\n')
	if err := writeExclusive(outputPath, rendered); err != nil {
		return entry, err
	}
	if err := writeExclusive(outputPath+".json", manifest); err != nil {
		_ = os.Remove(outputPath)
		return entry, err
	}
	return entry, nil
}

func writeExclusive(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err = f.Close(); err != nil {
		_ = os.Remove(path)
	}
	return err
}

// Render reads only the selected JPEG range from a RAW source.
func Render(source io.ReaderAt, size int64, extension string, targetLongEdge int) (ManifestEntry, []byte, error) {
	var entry ManifestEntry
	if size < 4 || targetLongEdge < 0 {
		return entry, nil, ErrInvalidImage
	}
	var header [8]byte
	if _, err := source.ReadAt(header[:min(int64(len(header)), size)], 0); err != nil {
		return entry, nil, ErrInvalidImage
	}
	ext := strings.ToLower(extension)
	var data []byte
	var orientation int
	var captureTime string
	switch {
	case header[0] == 0xff && header[1] == 0xd8 && (ext == ".jpg" || ext == ".jpeg"):
		if size > maxJPEGBytes {
			return entry, nil, ErrInvalidImage
		}
		var err error
		data, err = readRange(source, size, 0, size)
		if err != nil {
			return entry, nil, err
		}
		orientation, captureTime = jpegMetadata(data)
	case (ext == ".nef" || ext == ".cr2" || ext == ".arw" || ext == ".dng") &&
		((header[0] == 'I' && header[1] == 'I') || (header[0] == 'M' && header[1] == 'M')):
		var err error
		data, orientation, captureTime, err = rawPreview(source, size)
		if err != nil {
			return entry, nil, err
		}
	default:
		return entry, nil, ErrUnsupportedFormat
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return entry, nil, ErrInvalidImage
	}
	longEdge := max(cfg.Width, cfg.Height)
	if targetLongEdge == 0 {
		targetLongEdge = max(1, longEdge/2)
	}
	if targetLongEdge > longEdge {
		return entry, nil, ErrNoPreview
	}
	decoded, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return entry, nil, ErrInvalidImage
	}
	if orientation == 0 {
		orientation = 1
	}
	oriented := orient(decoded, orientation)
	width, height := oriented.Bounds().Dx(), oriented.Bounds().Dy()
	if max(width, height) > targetLongEdge {
		scale := max(width, height)
		width, height = max(1, width*targetLongEdge/scale), max(1, height*targetLongEdge/scale)
		scaled := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.CatmullRom.Scale(scaled, scaled.Bounds(), oriented, oriented.Bounds(), draw.Over, nil)
		oriented = scaled
	}
	var output bytes.Buffer
	if err := jpeg.Encode(&output, oriented, &jpeg.Options{Quality: 85}); err != nil {
		return entry, nil, err
	}
	rendered := output.Bytes()
	digest := sha256.Sum256(rendered)
	entry = ManifestEntry{Width: width, Height: height, Bytes: len(rendered), SHA256: hex.EncodeToString(digest[:]), OrientationApplied: orientation, CaptureTime: captureTime}
	return entry, rendered, nil
}

func readRange(source io.ReaderAt, size, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 1 || length > maxJPEGBytes || offset > size || length > size-offset {
		return nil, ErrInvalidImage
	}
	data := make([]byte, int(length))
	if _, err := source.ReadAt(data, offset); err != nil {
		return nil, ErrInvalidImage
	}
	return data, nil
}

func orient(src image.Image, orientation int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if orientation == 1 {
		return src
	}
	outW, outH := w, h
	if orientation >= 5 {
		outW, outH = h, w
	}
	out := image.NewRGBA(image.Rect(0, 0, outW, outH))
	for y := 0; y < outH; y++ {
		for x := 0; x < outW; x++ {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			out.Set(x, y, src.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return out
}
