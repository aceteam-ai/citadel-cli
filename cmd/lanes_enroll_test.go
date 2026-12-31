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

func TestRegisteredLanesEnrollIsInertAndWritesNothing(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	found, _, err := rootCmd.Find([]string{"lanes", "enroll"})
	if err != nil || found.Name() != "enroll" || found.Parent().Name() != "lanes" {
		t.Fatalf("lanes enroll is not registered on the root command: %v", err)
	}
	dir := t.TempDir()
	var output bytes.Buffer
	rootCmd.SetOut(&output)
	rootCmd.SetErr(&output)
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})
	rootCmd.SetArgs([]string{"lanes", "--node-config-dir", dir, "enroll", "Lane A"})
	if err := rootCmd.Execute(); !errors.Is(err, declaredsession.ErrConfig) {
		t.Fatalf("registered command on an invalid lane = %v", err)
	}
	// A valid name reaches the declared-session load; whatever that load
	// decides about this fixture directory, the unwired command must fail
	// and write no credential state.
	rootCmd.SetArgs([]string{"lanes", "--node-config-dir", dir, "enroll", "lane-a"})
	if err := rootCmd.Execute(); err == nil {
		t.Fatal("registered command enrolled a lane with no issuer wired")
	}
	if strings.Contains(output.String(), `"present"`) {
		t.Fatalf("registered command printed a receipt: %q", output.String())
	}
	for _, name := range []string{"lane-credential.key", "lane-credentials"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("registered command wrote %s: %v", name, err)
		}
	}
}

func TestLanesEnrollCommandRefusesInvalidOrDisabledLane(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	issuer := &laneEnrollmentFakeIssuer{}
	load := func(string) (declaredsession.Snapshot, error) {
		return declaredsession.Snapshot{Sessions: []declaredsession.Declaration{{Name: "lane-a", Enabled: true}, {Name: "lane-off"}}}, nil
	}
	for _, lane := range []string{"lane-off", "lane-unknown", "../lane-a", "Lane A"} {
		dir := t.TempDir()
		command := newLanesCommand(laneEnrollmentDeps{
			issuer: issuer, nodeID: func(context.Context) string { return "node-1" },
			store: func(string) laneenroll.Store { return approvedLaneStore{laneenroll.FileStore{NodeDir: dir}} }, load: load,
		})
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs([]string{"--node-config-dir", dir, "enroll", lane})
		if err := command.Execute(); !errors.Is(err, declaredsession.ErrConfig) {
			t.Fatalf("lane %q = %v", lane, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "lane-credentials")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lane %q wrote credential state: %v", lane, err)
		}
	}
	if issuer.calls != 0 {
		t.Fatalf("issuer called %d times for refused lanes", issuer.calls)
	}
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
