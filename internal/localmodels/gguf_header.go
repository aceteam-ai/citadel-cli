package localmodels

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"sort"
	"strings"
)

// GGUFHeaderLimit bounds the remote prefix read. A short header can leave the
// beginning of the weight data in that prefix.
const GGUFHeaderLimit = 24 << 20

type GGUFTensor struct {
	Name   string
	Bytes  uint64
	Offset uint64
}

type GGUFHeader struct {
	Architecture  string
	ContextLength uint64
	SplitNo       uint16
	SplitCount    uint16
	Tensors       []GGUFTensor
	DataOffset    uint64
	FileSize      uint64
	Path          string
}

type ggufReader struct{ *bytes.Reader }

func (r ggufReader) u32() (uint32, error) {
	var value uint32
	err := binary.Read(r.Reader, binary.LittleEndian, &value)
	return value, err
}

func (r ggufReader) u16() (uint16, error) {
	var value uint16
	err := binary.Read(r.Reader, binary.LittleEndian, &value)
	return value, err
}

func (r ggufReader) u64() (uint64, error) {
	var value uint64
	err := binary.Read(r.Reader, binary.LittleEndian, &value)
	return value, err
}

func (r ggufReader) string(max uint64) (string, error) {
	n, err := r.u64()
	if err != nil || n > max || n > uint64(r.Len()) {
		return "", fmt.Errorf("invalid GGUF string length")
	}
	value := make([]byte, int(n))
	if _, err := io.ReadFull(r.Reader, value); err != nil {
		return "", err
	}
	return string(value), nil
}

func (r ggufReader) skip(n uint64) error {
	if n > uint64(r.Len()) {
		return io.ErrUnexpectedEOF
	}
	_, err := r.Seek(int64(n), io.SeekCurrent)
	return err
}

// value reads only the scalar metadata used by the planner. Other values are
// skipped within the same bounded header, including nested arrays.
func (r ggufReader) value(kind uint32, depth int) (string, uint64, error) {
	if depth > 4 {
		return "", 0, fmt.Errorf("GGUF metadata nesting exceeds limit")
	}
	switch kind {
	case 0, 1, 7:
		if err := r.skip(1); err != nil {
			return "", 0, err
		}
	case 2, 3:
		v, err := r.u16()
		return "", uint64(v), err
	case 4, 5, 6:
		v, err := r.u32()
		return "", uint64(v), err
	case 8:
		v, err := r.string(1 << 20)
		return v, 0, err
	case 9:
		element, err := r.u32()
		if err != nil {
			return "", 0, err
		}
		count, err := r.u64()
		if err != nil || count > 1000000 {
			return "", 0, fmt.Errorf("GGUF metadata array exceeds limit")
		}
		for i := uint64(0); i < count; i++ {
			if _, _, err := r.value(element, depth+1); err != nil {
				return "", 0, err
			}
		}
	case 10, 11, 12:
		v, err := r.u64()
		return "", v, err
	default:
		return "", 0, fmt.Errorf("unsupported GGUF metadata type %d", kind)
	}
	return "", 0, nil
}

// ParseGGUFHeader accepts a bounded prefix and the trusted manifest's full
// file size. It derives tensor sizes from adjacent data offsets, not from the
// model's total download size or a guessed quantization ratio.
func ParseGGUFHeader(prefix []byte, fileSize uint64) (GGUFHeader, error) {
	if len(prefix) > GGUFHeaderLimit || len(prefix) < 24 || !bytes.Equal(prefix[:4], []byte("GGUF")) {
		return GGUFHeader{}, fmt.Errorf("invalid or oversized GGUF header")
	}
	r := ggufReader{bytes.NewReader(prefix[4:])}
	version, err := r.u32()
	if err != nil || version != 3 {
		return GGUFHeader{}, fmt.Errorf("unsupported GGUF version")
	}
	tensorCount, err := r.u64()
	if err != nil || tensorCount == 0 || tensorCount > 100000 {
		return GGUFHeader{}, fmt.Errorf("invalid GGUF tensor count")
	}
	metadataCount, err := r.u64()
	if err != nil || metadataCount > 100000 {
		return GGUFHeader{}, fmt.Errorf("invalid GGUF metadata count")
	}
	header := GGUFHeader{FileSize: fileSize}
	alignment := uint64(32)
	var splitNoSeen, splitCountSeen bool
	for i := uint64(0); i < metadataCount; i++ {
		key, err := r.string(65535)
		if err != nil {
			return GGUFHeader{}, err
		}
		kind, err := r.u32()
		if err != nil {
			return GGUFHeader{}, err
		}
		value, number, err := r.value(kind, 0)
		if err != nil {
			return GGUFHeader{}, err
		}
		switch {
		case key == "general.architecture" && kind == 8:
			header.Architecture = value
		case key == "general.alignment" && kind == 4:
			alignment = number
		case key == "split.no" && kind == 2:
			header.SplitNo = uint16(number)
			splitNoSeen = true
		case key == "split.count" && kind == 2:
			header.SplitCount = uint16(number)
			splitCountSeen = true
		case strings.HasSuffix(key, ".context_length") && (kind == 4 || kind == 10):
			header.ContextLength = number
		}
	}
	validSplit := splitNoSeen == splitCountSeen &&
		(!splitNoSeen || (header.SplitCount >= 2 && header.SplitNo < header.SplitCount))
	if alignment < 8 || alignment > 4096 || alignment&(alignment-1) != 0 || !validSplit ||
		(header.Architecture == "" && (!splitNoSeen || header.SplitNo == 0)) {
		return GGUFHeader{}, fmt.Errorf("invalid GGUF alignment or architecture")
	}
	header.Tensors = make([]GGUFTensor, 0, int(tensorCount))
	seen := make(map[string]bool, int(tensorCount))
	for i := uint64(0); i < tensorCount; i++ {
		name, err := r.string(64)
		if err != nil || name == "" || seen[name] {
			return GGUFHeader{}, fmt.Errorf("invalid GGUF tensor name")
		}
		seen[name] = true
		dimensions, err := r.u32()
		if err != nil || dimensions == 0 || dimensions > 4 {
			return GGUFHeader{}, fmt.Errorf("invalid GGUF tensor dimensions")
		}
		for j := uint32(0); j < dimensions; j++ {
			value, err := r.u64()
			if err != nil || value == 0 {
				return GGUFHeader{}, fmt.Errorf("invalid GGUF tensor dimension")
			}
		}
		if _, err := r.u32(); err != nil {
			return GGUFHeader{}, err
		}
		offset, err := r.u64()
		if err != nil || offset%alignment != 0 {
			return GGUFHeader{}, fmt.Errorf("invalid GGUF tensor offset")
		}
		header.Tensors = append(header.Tensors, GGUFTensor{Name: name, Offset: offset})
	}
	consumed := uint64(len(prefix) - r.Len())
	header.DataOffset = (consumed + alignment - 1) &^ (alignment - 1)
	if header.DataOffset >= fileSize {
		return GGUFHeader{}, fmt.Errorf("GGUF tensor data is missing")
	}
	available := fileSize - header.DataOffset
	sort.Slice(header.Tensors, func(i, j int) bool { return header.Tensors[i].Offset < header.Tensors[j].Offset })
	for i := range header.Tensors {
		end := available
		if i+1 < len(header.Tensors) {
			end = header.Tensors[i+1].Offset
		}
		if header.Tensors[i].Offset >= end || end > available {
			return GGUFHeader{}, fmt.Errorf("invalid GGUF tensor extent")
		}
		header.Tensors[i].Bytes = end - header.Tensors[i].Offset
	}
	return header, nil
}
