// internal/network/backend_userspace_test.go
// Pins the userspace backend's logging posture: runtime logs stay local, with
// no upload to the upstream log service (#2195).
package network

import (
	"testing"

	"tailscale.com/envknob"
)

// TestUserspaceBackendDisablesLogUpload verifies that building the tsnet
// backend opts out of logtail upload before Server.Start can construct it.
// tsnet reads TS_NO_LOGS_NO_SUPPORT when it builds the logtail transport, and
// setting it only for Start would leave later checks (hostinfo, audit logs)
// advertising upload support, so the opt-out is process-wide.
func TestUserspaceBackendDisablesLogUpload(t *testing.T) {
	t.Setenv("TS_NO_LOGS_NO_SUPPORT", "")

	b := newUserspaceBackend(ServerConfig{}, t.TempDir(), "")
	if b.srv == nil {
		t.Fatal("userspace backend has no tsnet server")
	}
	if b.srv.Logf == nil {
		t.Fatal("local Logf must stay wired when upload is disabled")
	}
	if !envknob.NoLogsNoSupport() {
		t.Fatal("userspace backend must opt out of upstream log upload")
	}
}
