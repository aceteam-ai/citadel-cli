//go:build !linux && !darwin

package harnessdriver

import (
	"errors"
	"testing"
)

func TestPrivateProfilesUnsupportedPlatformRefuses(t *testing.T) {
	if set, err := LoadPrivateProfiles(t.TempDir()); set != nil || !errors.Is(err, ErrProfileFile) {
		t.Fatal("unsupported private file validation accepted")
	}
}
