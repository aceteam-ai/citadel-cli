package cmd

import "testing"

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
