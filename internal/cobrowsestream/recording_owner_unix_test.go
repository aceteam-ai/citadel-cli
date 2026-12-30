//go:build linux || darwin

package cobrowsestream

import (
	"os"
	"syscall"
	"testing"
)

type recordingOwnerInfo struct {
	os.FileInfo
	sys any
}

func (i recordingOwnerInfo) Sys() any { return i.sys }

func TestOwnedRecordingDirectoryRefusesOtherUID(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !ownedRecordingDirectory(info) {
		t.Fatal("current uid was refused")
	}
	other := *info.Sys().(*syscall.Stat_t)
	other.Uid = uint32(os.Geteuid() + 1)
	if ownedRecordingDirectory(recordingOwnerInfo{FileInfo: info, sys: &other}) {
		t.Fatal("another uid was accepted")
	}
}
