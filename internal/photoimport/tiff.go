package photoimport

import (
	"bytes"
	"encoding/binary"
	"image/jpeg"
	"io"
)

const (
	maxIFDEntries = 256
	maxSubIFDs    = 16
	maxIFDs       = 16
)

type tiffReader struct {
	source io.ReaderAt
	size   int64
	order  binary.ByteOrder
}

func (t tiffReader) at(offset int64, n int) ([]byte, error) {
	if offset < 0 || n < 0 || offset > t.size || int64(n) > t.size-offset {
		return nil, ErrInvalidImage
	}
	b := make([]byte, n)
	if _, err := t.source.ReadAt(b, offset); err != nil {
		return nil, ErrInvalidImage
	}
	return b, nil
}

type ifd struct {
	orientation int
	captureTime string
	subIFDs     []uint32
	exifIFD     uint32
	jpegOffset  uint32
	jpegLength  uint32
	nextIFD     uint32
}

func (t tiffReader) parseIFD(offset uint32) (ifd, error) {
	var out ifd
	countBytes, err := t.at(int64(offset), 2)
	if err != nil {
		return out, err
	}
	count := int(t.order.Uint16(countBytes))
	if count > maxIFDEntries {
		return out, ErrInvalidImage
	}
	entries, err := t.at(int64(offset)+2, count*12+4)
	if err != nil {
		return out, err
	}
	for i := 0; i < count; i++ {
		e := entries[i*12 : (i+1)*12]
		tag, typ, n := t.order.Uint16(e), t.order.Uint16(e[2:]), t.order.Uint32(e[4:])
		value := t.order.Uint32(e[8:])
		switch tag {
		case 0x0112: // Orientation
			if typ != 3 || n != 1 || out.orientation != 0 {
				return out, ErrInvalidImage
			}
			out.orientation = int(t.order.Uint16(e[8:]))
			if out.orientation < 1 || out.orientation > 8 {
				return out, ErrInvalidImage
			}
		case 0x014a: // SubIFDs (LONG or IFD pointer)
			if (typ != 4 && typ != 13) || n == 0 || n > maxSubIFDs || len(out.subIFDs) != 0 {
				return out, ErrInvalidImage
			}
			if n == 1 {
				out.subIFDs = []uint32{value}
				break
			}
			b, err := t.at(int64(value), int(n)*4)
			if err != nil {
				return out, err
			}
			for j := uint32(0); j < n; j++ {
				out.subIFDs = append(out.subIFDs, t.order.Uint32(b[j*4:]))
			}
		case 0x8769: // EXIF IFD
			if typ != 4 || n != 1 || out.exifIFD != 0 {
				return out, ErrInvalidImage
			}
			out.exifIFD = value
		case 0x0201: // JPEGInterchangeFormat or JpgFromRawStart
			if typ != 4 || n != 1 || out.jpegOffset != 0 {
				return out, ErrInvalidImage
			}
			out.jpegOffset = value
		case 0x0202: // JPEGInterchangeFormatLength or JpgFromRawLength
			if typ != 4 || n != 1 || out.jpegLength != 0 {
				return out, ErrInvalidImage
			}
			out.jpegLength = value
		case 0x9003, 0x0132: // DateTimeOriginal or DateTime
			if typ != 2 || n < 19 || n > 32 {
				continue
			}
			var b []byte
			if n <= 4 {
				b = e[8 : 8+n]
			} else {
				b, err = t.at(int64(value), int(n))
				if err != nil {
					return out, err
				}
			}
			if validCaptureTime(b) && out.captureTime == "" {
				out.captureTime = string(b[:19])
			}
		}
	}
	if (out.jpegOffset == 0) != (out.jpegLength == 0) {
		return out, ErrInvalidImage
	}
	out.nextIFD = t.order.Uint32(entries[count*12:])
	return out, nil
}

func validCaptureTime(b []byte) bool {
	if len(b) < 19 || b[4] != ':' || b[7] != ':' || b[10] != ' ' || b[13] != ':' || b[16] != ':' {
		return false
	}
	for i, c := range b[:19] {
		if i == 4 || i == 7 || i == 10 || i == 13 || i == 16 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func tiffOrder(data []byte) binary.ByteOrder {
	if len(data) < 8 {
		return nil
	}
	if data[0] == 'I' && data[1] == 'I' {
		return binary.LittleEndian
	}
	if data[0] == 'M' && data[1] == 'M' {
		return binary.BigEndian
	}
	return nil
}

func rawPreview(source io.ReaderAt, size int64) ([]byte, int, string, error) {
	var h [8]byte
	if _, err := source.ReadAt(h[:], 0); err != nil {
		return nil, 0, "", ErrInvalidImage
	}
	order := tiffOrder(h[:])
	if order == nil || order.Uint16(h[2:]) != 42 {
		return nil, 0, "", ErrUnsupportedFormat
	}
	rootOffset := order.Uint32(h[4:])
	if rootOffset < 8 {
		return nil, 0, "", ErrInvalidImage
	}
	t := tiffReader{source, size, order}
	root, err := t.parseIFD(rootOffset)
	if err != nil {
		return nil, 0, "", err
	}
	if root.exifIFD != 0 {
		exif, err := t.parseIFD(root.exifIFD)
		if err != nil {
			return nil, 0, "", err
		}
		if exif.captureTime != "" {
			root.captureTime = exif.captureTime
		}
	}
	ifds := []ifd{root}
	visited := map[uint32]bool{rootOffset: true}
	pending := append([]uint32{root.nextIFD}, root.subIFDs...)
	for i := 0; i < len(pending); i++ {
		offset := pending[i]
		if offset == 0 {
			continue
		}
		if visited[offset] {
			return nil, 0, "", ErrInvalidImage
		}
		if len(ifds) >= maxIFDs {
			return nil, 0, "", ErrInvalidImage
		}
		visited[offset] = true
		child, err := t.parseIFD(offset)
		if err != nil {
			return nil, 0, "", err
		}
		ifds = append(ifds, child)
		pending = append(pending, child.nextIFD)
		pending = append(pending, child.subIFDs...)
	}
	var best ifd
	var bestArea int64
	for _, candidate := range ifds {
		if candidate.jpegLength == 0 {
			continue
		}
		offset, length := int64(candidate.jpegOffset), int64(candidate.jpegLength)
		if offset < 0 || length < 1 || length > maxJPEGBytes || offset > size || length > size-offset {
			return nil, 0, "", ErrInvalidImage
		}
		cfg, err := jpeg.DecodeConfig(io.NewSectionReader(source, offset, length))
		if err != nil {
			continue
		}
		area := int64(cfg.Width) * int64(cfg.Height)
		if cfg.Width < 1 || cfg.Height < 1 || area > maxPixels {
			return nil, 0, "", ErrInvalidImage
		}
		if area > bestArea {
			best, bestArea = candidate, area
		}
	}
	if bestArea == 0 {
		return nil, 0, "", ErrNoPreview
	}
	data, err := readRange(source, size, int64(best.jpegOffset), int64(best.jpegLength))
	if err != nil {
		return nil, 0, "", err
	}
	if root.orientation == 0 {
		root.orientation = best.orientation
	}
	if root.captureTime == "" {
		root.captureTime = best.captureTime
	}
	if root.orientation == 0 || root.captureTime == "" {
		previewOrientation, previewTime := jpegMetadata(data)
		if root.orientation == 0 {
			root.orientation = previewOrientation
		}
		if root.captureTime == "" {
			root.captureTime = previewTime
		}
	}
	return data, root.orientation, root.captureTime, nil
}

// jpegMetadata reads only the APP segments before the image scan.
func jpegMetadata(data []byte) (int, string) {
	for pos := 2; pos+4 <= len(data); {
		if data[pos] != 0xff {
			break
		}
		marker := data[pos+1]
		if marker == 0xda || marker == 0xd9 {
			break
		}
		length := int(binary.BigEndian.Uint16(data[pos+2:]))
		if length < 2 || pos+2+length > len(data) {
			break
		}
		if marker == 0xe1 && length >= 8 && bytes.Equal(data[pos+4:pos+10], []byte("Exif\x00\x00")) {
			return jpegEXIF(data[pos+10 : pos+2+length])
		}
		pos += 2 + length
	}
	return 1, ""
}

func jpegEXIF(data []byte) (int, string) {
	order := tiffOrder(data)
	if order == nil || order.Uint16(data[2:]) != 42 {
		return 1, ""
	}
	t := tiffReader{bytes.NewReader(data), int64(len(data)), order}
	root, err := t.parseIFD(order.Uint32(data[4:]))
	if err != nil {
		return 1, ""
	}
	if root.exifIFD != 0 {
		exif, err := t.parseIFD(root.exifIFD)
		if err == nil && exif.captureTime != "" {
			root.captureTime = exif.captureTime
		}
	}
	if root.orientation == 0 {
		root.orientation = 1
	}
	return root.orientation, root.captureTime
}
