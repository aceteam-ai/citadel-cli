package platform

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var errContainerImageUnknown = errors.New("browser-runtime image is not present; platform compatibility is not yet known")

type containerImagePlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant"`
}

func (p containerImagePlatform) normalized() containerImagePlatform {
	p.OS = strings.ToLower(strings.TrimSpace(p.OS))
	p.Architecture = strings.ToLower(strings.TrimSpace(p.Architecture))
	p.Variant = strings.ToLower(strings.TrimSpace(p.Variant))
	switch p.Architecture {
	case "x86_64", "x86-64":
		p.Architecture = "amd64"
	case "aarch64":
		p.Architecture = "arm64"
	}
	// Other spellings, including armv7, are not inferred: unknown variants
	// refuse selection rather than guessing an image ISA.
	// An omitted arm64 variant denotes the baseline v8 ISA.
	if p.Architecture == "arm64" && p.Variant == "" {
		p.Variant = "v8"
	}
	return p
}

func (p containerImagePlatform) String() string {
	s := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}

func (p containerImagePlatform) matches(other containerImagePlatform) bool {
	p, other = p.normalized(), other.normalized()
	return p.OS != "" && p.Architecture != "" && p == other
}

// Use the engine's platform, not the CLI process's: desktop engines may run
// Linux in a VM even when the CLI is a macOS or Windows process.
func engineImagePlatform(info string, podman bool) (containerImagePlatform, error) {
	var doc struct {
		OSType       string
		Architecture string
		Variant      string
		Host         struct {
			OS, Arch, Variant string
		}
	}
	if err := json.Unmarshal([]byte(info), &doc); err != nil {
		return containerImagePlatform{}, errors.New("container engine platform is unknown")
	}
	p := containerImagePlatform{doc.OSType, doc.Architecture, doc.Variant}
	if podman {
		p = containerImagePlatform{doc.Host.OS, doc.Host.Arch, doc.Host.Variant}
	}
	p = p.normalized()
	if p.OS == "" || p.Architecture == "" {
		return p, errors.New("container engine platform is unknown")
	}
	return p, nil
}

func checkImagePlatform(metadata string, target containerImagePlatform) error {
	var image containerImagePlatform
	if err := json.Unmarshal([]byte(metadata), &image); err != nil || image.OS == "" || image.Architecture == "" {
		return errors.New("browser-runtime image platform is unknown")
	}
	if !target.matches(image) {
		return fmt.Errorf("browser-runtime image platform %s does not match engine platform %s", image.normalized(), target)
	}
	return nil
}

// requireDigestPin enforces the sha256 digest pin of a browser-runtime image
// ref. It runs on every path (present locally or pulled), so a mutable ref can
// never be accepted just because it is already in the local store.
func requireDigestPin(image string) error {
	base, pin, pinned := strings.Cut(image, "@sha256:")
	// Lowercase-only: hex.DecodeString also accepts uppercase, which a pinned
	// digest should not silently rely on; the base ref may not be empty either.
	if !pinned || strings.TrimSpace(base) == "" || len(pin) != 64 || pin != strings.ToLower(pin) {
		return errors.New("browser-runtime image must be pinned by sha256 digest")
	}
	if _, err := hex.DecodeString(pin); err != nil {
		return errors.New("browser-runtime image must be pinned by sha256 digest")
	}
	return nil
}
