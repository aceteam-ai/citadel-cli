package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/laneenroll"
)

type laneEnrollmentFakeIssuer struct{ calls int }

type approvedLaneStore struct{ laneenroll.FileStore }

func (approvedLaneStore) HostApproved() (bool, error) { return true, nil }

func (f *laneEnrollmentFakeIssuer) Issue(_ context.Context, _, _ string) (laneenroll.Grant, error) {
	f.calls++
	return laneenroll.Grant{
		Credential: []byte("fixture-lane-token-123456"), NodeID: "node-1", Lane: "lane-a",
		Tools: []string{"mcp", "session"}, RequestsPerMinute: 60, AccountLabel: "account", HostApproved: true,
	}, nil
}

func TestLanesEnrollCommandInertUntilIssuerIsWired(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	dir := t.TempDir()
	load := func(string) (declaredsession.Snapshot, error) {
		return declaredsession.Snapshot{Sessions: []declaredsession.Declaration{{Name: "lane-a", Enabled: true}}}, nil
	}
	command := newLanesCommand(laneEnrollmentDeps{load: load})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--node-config-dir", dir, "enroll", "lane-a"})
	if err := command.Execute(); !errors.Is(err, laneenroll.ErrContractUnavailable) {
		t.Fatalf("unwired command = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "lane-credential.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unwired command wrote a key: %v", err)
	}
	issuer := &laneEnrollmentFakeIssuer{}
	store := approvedLaneStore{laneenroll.FileStore{NodeDir: dir}}
	command = newLanesCommand(laneEnrollmentDeps{
		issuer: issuer, nodeID: func(context.Context) string { return "node-1" },
		store: func(string) laneenroll.Store { return store }, load: load,
	})
	output.Reset()
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--node-config-dir", dir, "enroll", "lane-a"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if issuer.calls != 1 || !strings.Contains(output.String(), `"present":true`) || strings.Contains(output.String(), "fixture-lane-token") {
		t.Fatalf("invalid or secret-bearing receipt: calls=%d output=%q", issuer.calls, output.String())
	}
	if err := (laneenroll.Service{NodeID: "node-1", Store: store}).Preflight("lane-a"); err != nil {
		t.Fatalf("stored lane credential failed preflight: %v", err)
	}
}
