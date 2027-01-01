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

func fixtureSplitGGUFHeader(t *testing.T, splitNo, splitCount uint16, architecture, tensor string) ([]byte, uint64) {
	t.Helper()
	var b bytes.Buffer
	put := func(v any) {
		if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	str := func(s string) { put(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	put(uint32(3))
	put(uint64(1))
	metadataCount := uint64(3)
	if architecture != "" {
		metadataCount++
	}
	put(metadataCount)
	if architecture != "" {
		str("general.architecture")
		put(uint32(8))
		str(architecture)
	}
	str("split.no")
	put(uint32(2))
	put(splitNo)
	str("split.count")
	put(uint32(2))
	put(splitCount)
	str("split.tensors.count")
	put(uint32(5))
	put(int32(2))
	str(tensor)
	put(uint32(1))
	put(uint64(8))
	put(uint32(1))
	put(uint64(0))
	dataStart := uint64(b.Len()+31) &^ 31
	return b.Bytes(), dataStart + 64
}

func TestSplitGGUFInheritsFirstShardArchitecture(t *testing.T) {
	firstPrefix, firstSize := fixtureSplitGGUFHeader(t, 0, 2, "qwen4exp", "output.weight")
	secondPrefix, secondSize := fixtureSplitGGUFHeader(t, 1, 2, "", "per_layer_token_embd.weight")
	first, err := ParseGGUFHeader(firstPrefix, firstSize)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ParseGGUFHeader(secondPrefix, secondSize)
	if err != nil {
		t.Fatal(err)
	}
	first.Path = "model-00001-of-00002.gguf"
	second.Path = "model-00002-of-00002.gguf"
	hardware := GGUFHardware{GPUFreeBytes: 24_500_000_000, RAMFreeBytes: 52_000_000_000,
		DiskFreeBytes: 100_000_000_000, Driver: "cuda"}
	plan, err := PlanGGUFFit([]GGUFHeader{first, second}, hardware, 32768, false)
	if err != nil {
		t.Fatal(err)
	}
	if plan.LazyDiskBytes != 64 || plan.DownloadBytes != firstSize+secondSize {
		t.Fatalf("split tensor sizes were lost: %+v", plan)
	}
	if second.Architecture != "" {
		t.Fatal("planner mutated the caller's shard header")
	}
	if _, err := PlanGGUFFit([]GGUFHeader{second}, hardware, 32768, false); err == nil {
		t.Fatal("later shard was accepted without shard one")
	}
	second.SplitCount = 3
	if _, err := PlanGGUFFit([]GGUFHeader{first, second}, hardware, 32768, false); err == nil {
		t.Fatal("mismatched split metadata was accepted")
	}
}

func TestSplitGGUFFirstShardRequiresArchitecture(t *testing.T) {
	prefix, size := fixtureSplitGGUFHeader(t, 0, 2, "", "output.weight")
	if _, err := ParseGGUFHeader(prefix, size); err == nil {
		t.Fatal("first shard without architecture was accepted")
	}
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
