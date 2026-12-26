//go:build windows

package platform

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const dockerProgramFiles = `C:\Program Files`

// trustedWindowsDockerExecutable rejects a replaced, redirected, or writable
// component before an elevated process runs a Docker Desktop binary.
func trustedWindowsDockerExecutable(path string) bool {
	root := filepath.Clean(dockerProgramFiles)
	path = filepath.Clean(path)
	if !strings.HasPrefix(strings.ToLower(path), strings.ToLower(root)+`\`) {
		return false
	}
	for p := path; ; p = filepath.Dir(p) {
		if !protectedDockerPath(p) {
			return false
		}
		if strings.EqualFold(p, root) {
			return true
		}
	}
}

func privilegedDockerSID(sid string) bool {
	switch sid {
	case "S-1-5-32-544", // Administrators
		"S-1-5-18", // Local System
		"S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464": // TrustedInstaller
		return true
	default:
		return false
	}
}

const dockerWriteMask = 0x0002 | 0x0004 | 0x0010 | 0x0040 | 0x0100 |
	0x00010000 | 0x00040000 | 0x00080000 | 0x10000000 | 0x40000000

func protectedDockerPath(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(name)
	if err != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !privilegedDockerSID(owner.String()) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		if uint32(ace.Mask)&dockerWriteMask == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()
		if sid != "S-1-3-0" && !privilegedDockerSID(sid) {
			return false
		}
	}
	return true
}
