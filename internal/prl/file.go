package prl

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

// Encoded file format: JSON lines. The first line is the Header; every later
// line is one record {"r": row id, "k": deterministic key hex, "c": CLK as
// base64 of little-endian uint64 words, "b": blocking tokens}.
const (
	EncodedFormat  = "citadel-prl-encoded"
	EncodedVersion = 1
	// MaxRowIDBytes bounds a row id.
	MaxRowIDBytes = 256
	maxLineBytes  = 64 * 1024
	maxBlocks     = 8
)

// Header is the encoded file's first line.
type Header struct {
	Format         string `json:"format"`
	Version        int    `json:"version"`
	Params         Params `json:"params"`
	KeyFingerprint string `json:"key_fingerprint"`
}

type wireRecord struct {
	R string   `json:"r"`
	K string   `json:"k"`
	C string   `json:"c"`
	B []string `json:"b"`
}

// EncodedWriter writes an encoded file.
type EncodedWriter struct {
	w *bufio.Writer
}

// NewEncodedWriter writes the header line.
func NewEncodedWriter(w io.Writer, h Header) (*EncodedWriter, error) {
	h.Format, h.Version = EncodedFormat, EncodedVersion
	bw := bufio.NewWriter(w)
	if err := writeLine(bw, h); err != nil {
		return nil, err
	}
	return &EncodedWriter{w: bw}, nil
}

// Write appends one record.
func (ew *EncodedWriter) Write(rec Record) error {
	buf := make([]byte, 8*len(rec.CLK))
	for i, word := range rec.CLK {
		binary.LittleEndian.PutUint64(buf[8*i:], word)
	}
	return writeLine(ew.w, wireRecord{R: rec.RowID, K: rec.DetKey, C: base64.StdEncoding.EncodeToString(buf), B: rec.Blocks})
}

// Flush flushes buffered records.
func (ew *EncodedWriter) Flush() error { return ew.w.Flush() }

func writeLine(w *bufio.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	return w.WriteByte('\n')
}

// EncodedReader reads an encoded file after its header.
type EncodedReader struct {
	sc     *bufio.Scanner
	header Header
	words  int
	line   int
}

// OpenEncoded reads and checks only the header line.
func OpenEncoded(r io.Reader) (*EncodedReader, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), maxLineBytes)
	if !sc.Scan() {
		return nil, fmt.Errorf("%w: missing header", ErrInvalidInput)
	}
	var h Header
	if err := strictDecode(sc.Bytes(), &h); err != nil {
		return nil, fmt.Errorf("%w: header is not valid", ErrInvalidInput)
	}
	if h.Format != EncodedFormat || h.Version != EncodedVersion {
		return nil, fmt.Errorf("%w: not a version %d encoded file", ErrInvalidInput, EncodedVersion)
	}
	if err := h.Params.Validate(); err != nil {
		return nil, fmt.Errorf("%w: header parameters: %v", ErrInvalidInput, err)
	}
	if len(h.KeyFingerprint) != 32 {
		return nil, fmt.Errorf("%w: header key fingerprint", ErrInvalidInput)
	}
	return &EncodedReader{sc: sc, header: h, words: h.Params.FilterBits / 64, line: 1}, nil
}

// Header returns the checked header.
func (er *EncodedReader) Header() Header { return er.header }

// Next returns the next record, or io.EOF.
func (er *EncodedReader) Next() (Record, error) {
	if !er.sc.Scan() {
		if err := er.sc.Err(); err != nil {
			return Record{}, fmt.Errorf("%w: line %d is not readable", ErrInvalidInput, er.line+1)
		}
		return Record{}, io.EOF
	}
	er.line++
	var w wireRecord
	if err := strictDecode(er.sc.Bytes(), &w); err != nil {
		return Record{}, fmt.Errorf("%w: line %d is not a record", ErrInvalidInput, er.line)
	}
	raw, err := base64.StdEncoding.DecodeString(w.C)
	if err != nil || len(raw) != 8*er.words || len(w.K) != 64 || w.R == "" || len(w.R) > MaxRowIDBytes || len(w.B) > maxBlocks {
		return Record{}, fmt.Errorf("%w: line %d is not a record", ErrInvalidInput, er.line)
	}
	clk := make([]uint64, er.words)
	for i := range clk {
		clk[i] = binary.LittleEndian.Uint64(raw[8*i:])
	}
	return Record{RowID: w.R, DetKey: w.K, CLK: clk, Blocks: w.B}, nil
}

func strictDecode(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return fmt.Errorf("trailing data")
	}
	return nil
}
