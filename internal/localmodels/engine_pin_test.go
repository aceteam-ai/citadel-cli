package localmodels

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestEngineAssetVerifyRejectsCorruptionAndLengthMismatch(t *testing.T) {
	payload := "verified archive bytes"
	digest := sha256.Sum256([]byte(payload))
	asset := EngineAsset{Name: "fixture.zip", Size: int64(len(payload)), SHA256: fmt.Sprintf("%x", digest)}
	for _, tc := range []struct {
		name, data string
		bad        bool
	}{
		{name: "valid", data: payload},
		{name: "changed", data: "VERIFIED archive bytes", bad: true},
		{name: "short", data: payload[:len(payload)-1], bad: true},
		{name: "long", data: payload + "x", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := asset.Verify(strings.NewReader(tc.data)); (err != nil) != tc.bad {
				t.Fatalf("Verify() error = %v, bad = %v", err, tc.bad)
			}
		})
	}
}
