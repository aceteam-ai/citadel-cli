package vncdes

import (
	"bytes"
	"crypto/des"
	"testing"
)

func TestReverseBits(t *testing.T) {
	for in, want := range map[byte]byte{0x00: 0x00, 0x01: 0x80, 0x80: 0x01, 0xf0: 0x0f, 0x17: 0xe8, 0xff: 0xff} {
		if got := ReverseBits(in); got != want {
			t.Errorf("ReverseBits(%#x) = %#x, want %#x", in, got, want)
		}
	}
}

func TestNewCipherPadsTruncatesAndKeepsInput(t *testing.T) {
	plain := []byte("8 bytes!")
	ref := func(key [8]byte) []byte {
		for i := range key {
			key[i] = ReverseBits(key[i])
		}
		b, err := des.NewCipher(key[:])
		if err != nil {
			t.Fatal(err)
		}
		out := make([]byte, 8)
		b.Encrypt(out, plain)
		return out
	}
	enc := func(key []byte) []byte {
		b, err := NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]byte, 8)
		b.Encrypt(out, plain)
		return out
	}

	short := []byte("pw")
	if got, want := enc(short), ref([8]byte{'p', 'w'}); !bytes.Equal(got, want) {
		t.Errorf("short key not zero padded")
	}
	if string(short) != "pw" {
		t.Errorf("NewCipher modified its input: %q", short)
	}
	if got, want := enc([]byte("0123456789")), ref([8]byte{'0', '1', '2', '3', '4', '5', '6', '7'}); !bytes.Equal(got, want) {
		t.Errorf("long key not truncated to 8 bytes")
	}
}
