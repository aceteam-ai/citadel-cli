// Package vncdes holds the DES key quirk that every VNC implementation shares:
// the 8 key bytes are used with each byte's bit order reversed. Both the
// stored-password encoder in internal/platform and the RFB client's VNC
// Authentication response in internal/rfb build their cipher here, so the
// quirk has one implementation.
package vncdes

import (
	"crypto/cipher"
	"crypto/des"
)

// ReverseBits reverses the bit order in a byte.
func ReverseBits(b byte) byte {
	var result byte
	for i := 0; i < 8; i++ {
		result = (result << 1) | (b & 1)
		b >>= 1
	}
	return result
}

// NewCipher returns the DES block cipher VNC uses for key: its first 8 bytes,
// zero padded when shorter, each bit-reversed. The caller's slice is not
// modified.
func NewCipher(key []byte) (cipher.Block, error) {
	var k [8]byte
	copy(k[:], key)
	for i := range k {
		k[i] = ReverseBits(k[i])
	}
	block, err := des.NewCipher(k[:])
	clear(k[:])
	return block, err
}
