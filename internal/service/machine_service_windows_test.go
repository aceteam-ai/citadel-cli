//go:build windows

package service

import "testing"

// Named TestSupervisor* so the windows-latest per-user worker step runs it.
// It only queries: RpcSs always runs, and the made-up name never exists.
func TestSupervisorServiceProbe(t *testing.T) {
	if active, err := serviceActive("RpcSs"); err != nil || !active {
		t.Fatalf("RpcSs: active=%v err=%v", active, err)
	}
	if active, err := serviceActive("CitadelNoSuchServiceForTest"); err != nil || active {
		t.Fatalf("absent service: active=%v err=%v", active, err)
	}
}
