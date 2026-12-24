package network

import (
	"regexp"
	"testing"
)

// The session pipe is admin-only for v1 (#1121). This runs on every platform,
// so a change that re-adds an owner-user or Builtin Users ACE fails here even
// where the native Windows ACL test cannot run.
func TestSessionPipeSDDLIsAdminOnly(t *testing.T) {
	if sessionPipeSDDL != "D:P(A;;GA;;;SY)(A;;GA;;;BA)" {
		t.Fatalf("session pipe SDDL = %q; want a protected DACL granting only SYSTEM and Administrators", sessionPipeSDDL)
	}
	aces := regexp.MustCompile(`\(([^)]*)\)`).FindAllStringSubmatch(sessionPipeSDDL, -1)
	allowed := map[string]bool{"SY": true, "BA": true}
	for _, ace := range aces {
		sid := regexp.MustCompile(`;([^;]*)$`).FindStringSubmatch(ace[1])
		if sid == nil || !allowed[sid[1]] {
			t.Fatalf("session pipe ACE %q names a principal other than SYSTEM or Administrators", ace[1])
		}
	}
}
