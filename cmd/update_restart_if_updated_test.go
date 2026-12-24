// cmd/update_restart_if_updated_test.go
package cmd

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/update"
)

// citadel-cli#1576: --restart-if-updated restarts only when this run swapped
// the binary, so an hourly root timer never restarts a current worker.
func TestInstallRestartRequested(t *testing.T) {
	cases := []struct {
		restart, ifUpdated, applied, want bool
	}{
		{false, false, false, false},
		{false, false, true, false},
		{true, false, false, true},
		{true, false, true, true},
		{false, true, false, false},
		{false, true, true, true},
	}
	for _, c := range cases {
		if got := installRestartRequested(c.restart, c.ifUpdated, c.applied); got != c.want {
			t.Errorf("installRestartRequested(restart=%t, ifUpdated=%t, applied=%t) = %t, want %t",
				c.restart, c.ifUpdated, c.applied, got, c.want)
		}
	}
}

// The no-swap paths pass applied=false, so --restart-if-updated alone never
// reaches the restart closure when already current or superseded.
func TestRestartIfUpdatedDoesNotRestartOnNoOp(t *testing.T) {
	original := rematerializeManagedUnitsFn
	t.Cleanup(func() { rematerializeManagedUnitsFn = original })
	for _, disposition := range []update.ApplyDisposition{update.AlreadyCurrent, update.Superseded} {
		var order []string
		rematerializeManagedUnitsFn = func(func(string, ...any)) ([]string, error) {
			order = append(order, "refresh")
			return nil, nil
		}
		var out bytes.Buffer
		handled, err := finishManualNoOp(update.ApplyResult{Disposition: disposition}, &out,
			installRestartRequested(false, true, false),
			func() error { order = append(order, "restart"); return nil })
		if err != nil || !handled {
			t.Fatalf("%v: handled=%t err=%v", disposition, handled, err)
		}
		if !reflect.DeepEqual(order, []string{"refresh"}) {
			t.Fatalf("%v: restart-if-updated restarted on a no-op: %v", disposition, order)
		}
	}
}

func TestUpdateInstallRefusesBothRestartFlags(t *testing.T) {
	origRestart, origIf := updateInstallRestart, updateInstallRestartIfUpdated
	t.Cleanup(func() { updateInstallRestart, updateInstallRestartIfUpdated = origRestart, origIf })
	updateInstallRestart, updateInstallRestartIfUpdated = true, true
	err := updateInstallCmd.RunE(updateInstallCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("err = %v, want refusal of both flags", err)
	}
}

func TestUpdateInstallHasRestartIfUpdatedFlag(t *testing.T) {
	if updateInstallCmd.Flags().Lookup("restart-if-updated") == nil {
		t.Fatal("update install has no --restart-if-updated flag")
	}
}
