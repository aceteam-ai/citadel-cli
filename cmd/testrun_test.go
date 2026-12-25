package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/testrun"
)

func fakeTestrunDeps(t *testing.T, r testrun.Receipt, runErr error, got *testrun.Cap) testrunDeps {
	t.Helper()
	slots := filepath.Join(t.TempDir(), "slots")
	return testrunDeps{
		slotDir:  func() string { return slots },
		hostname: func() (string, error) { return "host-a", nil },
		run: func(_ context.Context, _ testrun.Spec, c testrun.Cap, node string, _, _ io.Writer) (testrun.Receipt, error) {
			if got != nil {
				*got = c
			}
			r.Node = node
			return r, runErr
		},
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	}
}

func baseTestrunOpts() testrunOptions {
	return testrunOptions{Timeout: time.Minute, Slots: 2, Nice: 5, SlotWait: time.Second}
}

func TestRunTestrunPassesExitCodeThrough(t *testing.T) {
	for _, tc := range []struct {
		r    testrun.Receipt
		want int
	}{
		{testrun.Receipt{ExitCode: 0}, 0},
		{testrun.Receipt{ExitCode: 3}, 3},
		{testrun.Receipt{ExitCode: -1, Signaled: true}, 1},
		{testrun.Receipt{ExitCode: -1, TimedOut: true}, testrunTimeoutExitCode},
	} {
		var c testrun.Cap
		code, err := runTestrun(context.Background(), baseTestrunOpts(), []string{"true"}, fakeTestrunDeps(t, tc.r, nil, &c))
		if err != nil || code != tc.want {
			t.Fatalf("receipt %+v: code=%d err=%v, want %d", tc.r, code, err, tc.want)
		}
		if c.Slots != 2 || c.Nice != 5 || c.SlotWait != time.Second || c.SlotDir == "" {
			t.Fatalf("cap not passed through: %+v", c)
		}
	}
}

func TestRunTestrunNoSlotIsAnError(t *testing.T) {
	_, err := runTestrun(context.Background(), baseTestrunOpts(), []string{"true"}, fakeTestrunDeps(t, testrun.Receipt{}, testrun.ErrNoSlot, nil))
	if !errors.Is(err, testrun.ErrNoSlot) {
		t.Fatalf("err = %v", err)
	}
}

func TestRunTestrunWritesOwnerOnlyReceipt(t *testing.T) {
	opts := baseTestrunOpts()
	opts.Receipt = filepath.Join(t.TempDir(), "receipt.json")
	r := testrun.Receipt{Version: "1", Placement: testrun.PlacementLocal, FallbackReason: testrun.FallbackNoRemotePlacement, ExitCode: 2}
	code, err := runTestrun(context.Background(), opts, []string{"true"}, fakeTestrunDeps(t, r, nil, nil))
	if err != nil || code != 2 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	b, err := os.ReadFile(opts.Receipt)
	if err != nil {
		t.Fatal(err)
	}
	var got testrun.Receipt
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Placement != "local" || got.FallbackReason != testrun.FallbackNoRemotePlacement || got.ExitCode != 2 || got.Node != "host-a" {
		t.Fatalf("receipt = %+v", got)
	}
	if st, _ := os.Stat(opts.Receipt); st.Mode().Perm() != 0o600 {
		t.Fatalf("receipt mode = %v", st.Mode().Perm())
	}
}

func TestTestrunSkipsNodeStartup(t *testing.T) {
	if !isTestrunCommand(testrunCmd) || isTestrunCommand(rootCmd) {
		t.Fatal("startup exemption not scoped to the testrun leaf")
	}
	if testrunCmd.Flags().HasFlags() && testrunCmd.Flags().Lookup("timeout") == nil {
		t.Fatal("missing flags")
	}
}
