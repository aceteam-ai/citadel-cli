package cmd

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestWorkspaceProxyShimIsHiddenAndRequiresSocket(t *testing.T) {
	command := newWorkspaceProxyShimCommand()
	if !command.Hidden {
		t.Fatal("workspace proxy shim must stay hidden")
	}
	if err := command.Args(command, nil); err == nil {
		t.Fatal("workspace proxy shim accepted a missing socket")
	}
	if err := command.Args(command, []string{"socket", "canary"}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceProxyShimStartupExemptionIsExactLeaf(t *testing.T) {
	root := &cobra.Command{Use: "citadel"}
	shim := newWorkspaceProxyShimCommand()
	root.AddCommand(shim)
	shim.AddCommand(&cobra.Command{Use: "nested"})
	other := &cobra.Command{Use: "other"}
	root.AddCommand(other)
	for _, tc := range []struct {
		command *cobra.Command
		want    bool
	}{
		{nil, false},
		{root, false},
		{shim, true},
		{shim.Commands()[0], false},
		{other, false},
	} {
		if got := isWorkspaceProxyShimCommand(tc.command); got != tc.want {
			t.Fatalf("workspace shim exemption for %v: got %t, want %t", tc.command, got, tc.want)
		}
	}
}
