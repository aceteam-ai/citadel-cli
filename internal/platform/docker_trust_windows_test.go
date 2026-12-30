//go:build windows

package platform

import "testing"

func TestTrustedWindowsDockerExecutableRejectsUnprotectedPaths(t *testing.T) {
	if trustedWindowsDockerExecutable(`C:\Users\Public\Docker Desktop.exe`) {
		t.Fatal("executable outside Program Files accepted")
	}
	if protectedDockerPath(t.TempDir()) {
		t.Fatal("user-writable directory accepted")
	}
}

func TestPrivilegedDockerSID(t *testing.T) {
	if !privilegedDockerSID("S-1-5-32-544") || !privilegedDockerSID("S-1-5-18") {
		t.Fatal("built-in privileged principal rejected")
	}
	if privilegedDockerSID("S-1-5-32-545") || privilegedDockerSID("S-1-5-21-1234") {
		t.Fatal("unprivileged principal accepted")
	}
}
