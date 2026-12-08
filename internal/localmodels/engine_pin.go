package localmodels

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
)

// EngineBuild is the upstream llama.cpp release pinned in this Citadel build.
const EngineBuild = "b12977"

// EngineAsset records one release archive and its upstream SHA256 digest.
type EngineAsset struct {
	Name   string
	Size   int64
	SHA256 string
}

func (a EngineAsset) URL() string {
	return "https://github.com/ggml-org/llama.cpp/releases/download/" + EngineBuild + "/" + a.Name
}

// Verify refuses a changed, truncated or oversized archive.
func (a EngineAsset) Verify(r io.Reader) error {
	want, err := hex.DecodeString(a.SHA256)
	if a.Size <= 0 || err != nil || len(want) != sha256.Size {
		return fmt.Errorf("invalid pin for %s", a.Name)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, a.Size+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", a.Name, err)
	}
	if n != a.Size {
		return fmt.Errorf("size mismatch for %s", a.Name)
	}
	got := h.Sum(nil)
	var diff byte
	for i := range got {
		diff |= got[i] ^ want[i]
	}
	if diff != 0 {
		return fmt.Errorf("digest mismatch for %s", a.Name)
	}
	return nil
}

// WindowsEngineAssets returns the pinned Windows x64 variants. CUDA variants
// include their separate runtime archive. The caller receives its own map.
func WindowsEngineAssets() map[string][]EngineAsset {
	return map[string][]EngineAsset{
		"cuda-13.5": {
			{Name: "llama-b12977-bin-win-cuda-13.5-x64.zip", Size: 234761095, SHA256: "9498ee96fc0f1864422d0d9cc82edb0d5e604e3dc1b4dc80560d356a5d623a6e"},
			{Name: "cudart-llama-bin-win-cuda-13.5-x64.zip", Size: 426314199, SHA256: "c2bf4cc202bfbaaa7a0b75f5082457c3811326947bb216059b72839d844e9cba"},
		},
		"cuda-12.4": {
			{Name: "llama-b12977-bin-win-cuda-12.4-x64.zip", Size: 375547503, SHA256: "0a95aeee1a1289fb88b982f40885d9a404a5d924d127c8f8b75e6242a24a9591"},
			{Name: "cudart-llama-bin-win-cuda-12.4-x64.zip", Size: 391443627, SHA256: "8c79a9b226de4b3cacfd1f83d24f962d0773be79f1e7b75c6af4ded7e32ae1d6"},
		},
		"vulkan": {{Name: "llama-b12977-bin-win-vulkan-x64.zip", Size: 38599391, SHA256: "7eb25d19b6279242eadcd6bca45a1ffb2660b7de7fe074014ae6e2dc739c511f"}},
		"cpu":    {{Name: "llama-b12977-bin-win-cpu-x64.zip", Size: 25598865, SHA256: "1c61e1b217253870cd32b1f8b066c8d9873776b30a3f26720f33468361dd78f8"}},
	}
}
