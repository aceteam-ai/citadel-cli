package cmd

import (
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

func TestMergeDeclaredReports(t *testing.T) {
	if mergeDeclaredReports(nil, nil) != nil {
		t.Fatal("nothing to report must stay unwired")
	}
	container := []declaredsession.SessionReport{{Name: "box", Runtime: "container", State: "awake"}}
	containerFn := func() []declaredsession.SessionReport { return container }
	host := &declaredsession.Report{ConfigError: true, Sessions: []declaredsession.SessionReport{{Name: "lane", State: "running"}}}
	hostFn := func() *declaredsession.Report { return host }
	noHost := func() *declaredsession.Report { return nil }
	noContainer := func() []declaredsession.SessionReport { return nil }

	got := mergeDeclaredReports(hostFn, containerFn)()
	if !got.ConfigError || len(got.Sessions) != 2 || got.Sessions[0].Name != "lane" || got.Sessions[1].Name != "box" {
		t.Fatalf("merged = %+v", got)
	}
	if len(host.Sessions) != 1 {
		t.Fatal("merge modified the cached host report")
	}

	// No host reconciler (not Linux) or no host sessions: containers alone.
	for _, h := range []func() *declaredsession.Report{nil, noHost} {
		got = mergeDeclaredReports(h, containerFn)()
		if got == nil || got.ConfigError || len(got.Sessions) != 1 || got.Sessions[0].Name != "box" {
			t.Fatalf("container only = %+v", got)
		}
	}

	// Container cache not filled yet: the host report alone, and nil stays nil.
	if got = mergeDeclaredReports(hostFn, noContainer)(); got != host {
		t.Fatalf("host only = %+v", got)
	}
	if mergeDeclaredReports(noHost, noContainer)() != nil {
		t.Fatal("an empty node must omit the heartbeat block")
	}
}
