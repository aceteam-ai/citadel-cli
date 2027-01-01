package prl

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"math"
	"math/bits"
	"strings"
)

// Default and bounded encoding parameters.
const (
	DefaultFilterBits = 1024
	DefaultHashCount  = 20
	MinFilterBits     = 512
	MaxFilterBits     = 4096
	MinHashCount      = 1
	MaxHashCount      = 64
	MaxBLIPFlip       = 0.25
)

// Params are the encoding parameters recorded in every encoded file header.
type Params struct {
	FilterBits int      `json:"filter_bits"`
	HashCount  int      `json:"hash_count"`
	Fields     []string `json:"fields"`
	// BLIPFlip is the per-bit flip probability of the optional BLIP noise.
	// Zero (the default) adds no noise.
	BLIPFlip float64 `json:"blip_flip_probability"`
}

// Validate checks the parameter bounds and the field set.
func (p Params) Validate() error {
	if p.FilterBits < MinFilterBits || p.FilterBits > MaxFilterBits || p.FilterBits%64 != 0 {
		return fmt.Errorf("%w: filter_bits must be a multiple of 64 in [%d, %d]", ErrInvalidParams, MinFilterBits, MaxFilterBits)
	}
	if p.HashCount < MinHashCount || p.HashCount > MaxHashCount {
		return fmt.Errorf("%w: hash_count must be in [%d, %d]", ErrInvalidParams, MinHashCount, MaxHashCount)
	}
	if math.IsNaN(p.BLIPFlip) || p.BLIPFlip < 0 || p.BLIPFlip > MaxBLIPFlip {
		return fmt.Errorf("%w: blip_flip_probability must be in [0, %v]", ErrInvalidParams, MaxBLIPFlip)
	}
	if len(p.Fields) < 2 || p.Fields[0] != FieldName || p.Fields[1] != FieldDOB {
		return fmt.Errorf("%w: fields must start with name and dob", ErrInvalidParams)
	}
	want := 2
	for _, f := range fieldOrder[2:] {
		if want < len(p.Fields) && p.Fields[want] == f {
			want++
		}
	}
	if want != len(p.Fields) {
		return fmt.Errorf("%w: fields must be a subset of the known fields in fixed order", ErrInvalidParams)
	}
	return nil
}

// sameEncoding reports whether two files were encoded comparably.
func (p Params) sameEncoding(o Params) bool {
	return p.FilterBits == o.FilterBits && p.HashCount == o.HashCount && strings.Join(p.Fields, ",") == strings.Join(o.Fields, ",")
}

// Record is one encoded row. RowID is the local opaque id; it stays in
// node-local files.
type Record struct {
	RowID  string   `json:"r"`
	DetKey string   `json:"k"`
	CLK    []uint64 `json:"-"`
	Blocks []string `json:"b"`
}

// Encoder turns normalized rows into Records.
type Encoder struct {
	params Params
	det    []byte
	clk    []byte
	block  []byte
	// rand is the BLIP noise source; nil is crypto/rand.
	rand func([]byte) error
}

// NewEncoder derives the purpose keys from k.
func NewEncoder(k *Key, p Params) (*Encoder, error) {
	if k == nil {
		return nil, ErrKeyMissing
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &Encoder{
		params: p,
		det:    k.derive(domainDet),
		clk:    k.derive(domainCLK),
		block:  k.derive(domainBlock),
	}, nil
}

// Encode encodes one row of already normalized values, keyed by field name.
// It returns false when name or dob is empty.
func (e *Encoder) Encode(rowID string, values map[string]string) (Record, bool, error) {
	if values[FieldName] == "" || values[FieldDOB] == "" {
		return Record{}, false, nil
	}
	rec := Record{RowID: rowID}

	// Deterministic key: HMAC-SHA256(det, "field=value" joined by 0x1f) in the
	// fixed field order, over the fields this file maps.
	parts := make([]string, 0, len(e.params.Fields))
	for _, f := range e.params.Fields {
		parts = append(parts, f+"="+values[f])
	}
	m := hmac.New(sha256.New, e.det)
	m.Write([]byte(strings.Join(parts, "\x1f")))
	rec.DetKey = hex.EncodeToString(m.Sum(nil))

	rec.CLK = e.clkFor(values)
	if e.params.BLIPFlip > 0 {
		if err := e.blip(rec.CLK); err != nil {
			return Record{}, false, err
		}
	}
	rec.Blocks = e.blocksFor(values)
	return rec, true, nil
}

// Tokens returns the CLK tokens for the normalized values. Names, postal codes
// and health numbers contribute padded bigrams; the date of birth contributes
// year, month and day tokens. Each token carries its field prefix.
func Tokens(fields []string, values map[string]string) []string {
	var out []string
	for _, f := range fields {
		v := values[f]
		if v == "" {
			continue
		}
		switch f {
		case FieldName:
			out = append(out, bigrams("n:", v)...)
		case FieldDOB:
			out = append(out, "d:y:"+v[0:4], "d:m:"+v[4:6], "d:d:"+v[6:8])
		case FieldPostalCode:
			out = append(out, bigrams("p:", v)...)
		case FieldHealthNumber:
			out = append(out, bigrams("h:", v)...)
		}
	}
	return out
}

func bigrams(prefix, v string) []string {
	r := []rune(" " + v + " ")
	out := make([]string, 0, len(r)-1)
	for i := 0; i+1 < len(r); i++ {
		out = append(out, prefix+string(r[i:i+2]))
	}
	return out
}

// clkFor sets hash_count bits per token by double hashing:
// h = HMAC-SHA256(clk, token), h1 = big-endian uint64 of h[0:8],
// h2 = big-endian uint64 of h[8:16] with the low bit set, and bit i is
// (h1 + i*h2 mod 2^64) mod filter_bits.
func (e *Encoder) clkFor(values map[string]string) []uint64 {
	filter := make([]uint64, e.params.FilterBits/64)
	L := uint64(e.params.FilterBits)
	var m hash.Hash = hmac.New(sha256.New, e.clk)
	for _, tok := range Tokens(e.params.Fields, values) {
		m.Reset()
		m.Write([]byte(tok))
		h := m.Sum(nil)
		h1 := binary.BigEndian.Uint64(h[0:8])
		h2 := binary.BigEndian.Uint64(h[8:16]) | 1
		for i := 0; i < e.params.HashCount; i++ {
			pos := (h1 + uint64(i)*h2) % L
			filter[pos/64] |= 1 << (pos % 64)
		}
	}
	return filter
}

// blip flips each bit independently with probability BLIPFlip.
func (e *Encoder) blip(filter []uint64) error {
	fill := e.rand
	if fill == nil {
		fill = func(b []byte) error { _, err := rand.Read(b); return err }
	}
	buf := make([]byte, 8)
	threshold := uint64(e.params.BLIPFlip * float64(math.MaxUint64))
	for i := 0; i < len(filter)*64; i++ {
		if err := fill(buf); err != nil {
			return fmt.Errorf("prl: blip randomness: %w", err)
		}
		if binary.BigEndian.Uint64(buf) < threshold {
			filter[i/64] ^= 1 << (uint(i) % 64)
		}
	}
	return nil
}

// blocksFor returns the keyed blocking tokens: the full date of birth, and the
// birth year with the first two letters of the first and of the last name
// token. Each is the first 8 bytes, hex, of HMAC-SHA256(block, label).
func (e *Encoder) blocksFor(values map[string]string) []string {
	dob := values[FieldDOB]
	name := strings.Fields(values[FieldName])
	labels := []string{"dob|" + dob}
	if len(name) > 0 {
		labels = append(labels, "yf|"+dob[0:4]+"|"+prefix2(name[0]))
		labels = append(labels, "yl|"+dob[0:4]+"|"+prefix2(name[len(name)-1]))
	}
	out := make([]string, 0, len(labels))
	seen := map[string]bool{}
	m := hmac.New(sha256.New, e.block)
	for _, l := range labels {
		m.Reset()
		m.Write([]byte(l))
		tok := hex.EncodeToString(m.Sum(nil)[:8])
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	return out
}

func prefix2(s string) string {
	if len(s) > 2 {
		return s[:2]
	}
	return s
}

// Dice is 2|a AND b| / (|a| + |b|); two empty filters score 0.
func Dice(a, b []uint64) float64 {
	if len(a) != len(b) {
		return 0
	}
	var inter, na, nb int
	for i := range a {
		inter += bits.OnesCount64(a[i] & b[i])
		na += bits.OnesCount64(a[i])
		nb += bits.OnesCount64(b[i])
	}
	if na+nb == 0 {
		return 0
	}
	return 2 * float64(inter) / float64(na+nb)
}
