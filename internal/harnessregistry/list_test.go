package harnessregistry

import (
	"context"
	"errors"
	"testing"
)

func TestListReportsInstalledAndTestedVersions(t *testing.T) {
	reg, err := Parse(EmbeddedJSON())
	if err != nil {
		t.Fatal(err)
	}
	probes := map[string]Probe{
		"opencode": {Installed: true, Version: "1.19.6"},           // tested
		"qwen":     {Installed: true, Version: "9.9.9"},            // untested
		"pi":       {Installed: true},                              // version unreadable
		"claude":   {Installed: false},                             // missing
		"codex":    {Installed: true, Version: "0.1.0", Note: "x"}, // no tested versions at all
	}
	rows := List(context.Background(), reg, func(_ context.Context, binary string) (Probe, error) {
		return probes[binary], nil
	})
	want := map[string]string{
		"opencode": VersionTested, "qwen": VersionUntested, "pi": VersionUnknown,
		"claude": VersionNotInstalled, "codex": VersionUntested,
	}
	for _, r := range rows {
		if r.VersionStatus != want[r.ID] {
			t.Errorf("%s: status %s, want %s", r.ID, r.VersionStatus, want[r.ID])
		}
		if r.Installed != probes[r.ID].Installed {
			t.Errorf("%s: installed = %v", r.ID, r.Installed)
		}
		if r.TestedVersions == nil {
			t.Errorf("%s: tested_versions must be an empty list, not null", r.ID)
		}
	}
	if rows[4].Note != "x" || rows[4].InstalledVersion != "0.1.0" {
		t.Errorf("codex row = %+v", rows[4])
	}
}

func TestListProbeErrorIsReportedNotFatal(t *testing.T) {
	reg, _ := Default()
	rows := List(context.Background(), reg, func(context.Context, string) (Probe, error) {
		return Probe{}, errors.New("nothing was run")
	})
	for _, r := range rows {
		if r.VersionStatus != VersionUnprobed || r.Installed || r.Note == "" {
			t.Errorf("%s: %+v", r.ID, r)
		}
	}
}
