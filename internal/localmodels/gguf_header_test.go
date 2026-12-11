package localmodels

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func fixtureGGUFHeader(t *testing.T) ([]byte, uint64) {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("GGUF")
	put := func(v any) {
		if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	str := func(s string) { put(uint64(len(s))); b.WriteString(s) }
	put(uint32(3))
	put(uint64(2))
	put(uint64(3))
	str("general.architecture")
	put(uint32(8))
	str("qwen4exp")
	str("general.alignment")
	put(uint32(4))
	put(uint32(32))
	str("qwen4exp.context_length")
	put(uint32(4))
	put(uint32(131072))
	str("blk.0.ffn_gate_exps.weight")
	put(uint32(2))
	put(uint64(16))
	put(uint64(8))
	put(uint32(12))
	put(uint64(0))
	str("token_embd.weight")
	put(uint32(2))
	put(uint64(8))
	put(uint64(8))
	put(uint32(1))
	put(uint64(64))
	dataStart := uint64(b.Len()+31) &^ 31
	return b.Bytes(), dataStart + 160
}

func TestParseGGUFHeaderUsesTensorExtents(t *testing.T) {
	prefix, size := fixtureGGUFHeader(t)
	header, err := ParseGGUFHeader(prefix, size)
	if err != nil {
		t.Fatal(err)
	}
	if header.Architecture != "qwen4exp" || header.ContextLength != 131072 ||
		header.Tensors[0].Name != "blk.0.ffn_gate_exps.weight" || header.Tensors[0].Bytes != 64 ||
		header.Tensors[1].Bytes != 96 {
		t.Fatalf("wrong GGUF header projection: %+v", header)
	}
}

func TestParseGGUFHeaderRejectsBadBounds(t *testing.T) {
	prefix, size := fixtureGGUFHeader(t)
	for _, tc := range []struct {
		name   string
		prefix []byte
		size   uint64
	}{
		{"truncated", prefix[:len(prefix)-1], size},
		{"no data", prefix, 1},
		{"oversized prefix", make([]byte, GGUFHeaderLimit+1), size},
		{"bad version", append(append([]byte{}, prefix[:4]...), append([]byte{4, 0, 0, 0}, prefix[8:]...)...), size},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseGGUFHeader(tc.prefix, tc.size); err == nil {
				t.Fatal("unsafe GGUF header accepted")
			}
		})
	}
}
