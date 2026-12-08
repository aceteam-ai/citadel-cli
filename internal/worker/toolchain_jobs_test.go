package worker

import "testing"

// TestToolchainJobsAreRegistered pins that both declared-session toolchain jobs
// reach a handler on a node with no optional directories configured: they read
// the declaration from the node's own store and need no workspace or manifest.
func TestToolchainJobsAreRegistered(t *testing.T) {
	runner := NewRunner(NewMockJobSource("fake", nil), CreateLegacyHandlersWithOpts(LegacyHandlerOpts{}), RunnerConfig{})
	for _, jobType := range []string{JobTypeToolchainCheck, JobTypeToolchainEnsure} {
		if !runner.CanHandle(jobType) {
			t.Fatalf("%s is not registered with default options", jobType)
		}
	}
}
