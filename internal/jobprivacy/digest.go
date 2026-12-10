package jobprivacy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"sync"
)

var (
	inputDigestKeyOnce sync.Once
	inputDigestKey     [sha256.Size]byte
)

// InputDigest returns a keyed digest of content for retained diagnostics. The
// key is random per process, so the digest cannot be matched against a guessed
// typed value the way a plain hash can, while remaining stable for the life of
// the process.
func InputDigest(content string) string {
	inputDigestKeyOnce.Do(func() {
		if _, err := rand.Read(inputDigestKey[:]); err != nil {
			panic("jobprivacy: cannot create input digest key: " + err.Error())
		}
	})
	mac := hmac.New(sha256.New, inputDigestKey[:])
	_, _ = mac.Write([]byte(content))
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
}
