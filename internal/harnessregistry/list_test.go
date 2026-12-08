package harnessregistry

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestListReportsInstalledAndTestedVersions(t *testing.T) {
	reg, err := Parse(EmbeddedJSON())
	if err != nil {
		t.Fatal(err)
	}
	probes := map[string]Probe{
		"opencode":    {Installed: true, Version: "1.19.6"},           // tested
		"qwen":        {Installed: true, Version: "9.9.9"},            // untested
		"pi":          {Installed: true},                              // version unreadable
		"claude":      {Installed: false},                             // missing
		"codex":       {Installed: true, Version: "0.1.0", Note: "x"}, // no tested versions at all
		"agy":         {Installed: true, Version: "1.5.25"},           // tested; probed by binary name
		"antigravity": {Installed: true, Version: "1.5.25"},           // the same, read back by id in the checks below
	}
	rows := List(context.Background(), reg, func(_ context.Context, binary string) (Probe, error) {
		return probes[binary], nil
	})
	want := map[string]string{
		"opencode": VersionTested, "qwen": VersionUntested, "pi": VersionUnknown,
		"claude": VersionNotInstalled, "codex": VersionUntested, "antigravity": VersionTested,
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
	if rows[5].ID != "antigravity" || rows[5].Auth != AuthSeat || rows[5].Wire != WireNone || !rows[5].ACP {
		t.Errorf("antigravity row = %+v", rows[5])
	}
	for _, r := range rows[:5] {
		if r.Auth != AuthGateway || r.ACP {
			t.Errorf("%s: auth %q acp %v, want the gateway default and no ACP", r.ID, r.Auth, r.ACP)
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

func TestListStripsControlCharactersFromProbeText(t *testing.T) {
	reg, _ := Default()
	rows := List(context.Background(), reg, func(_ context.Context, binary string) (Probe, error) {
		return Probe{Installed: true, Version: "\x1b[2J\x1b]0;owned\x07" + "1.2.3" + strings.Repeat("z", 500), Note: "a\x00b\nc"}, nil
	})
	for _, r := range rows {
		for _, v := range []string{r.InstalledVersion, r.Note} {
			for _, c := range v {
				if c < 0x20 || c > 0x7e {
					t.Fatalf("%s: control or non-ASCII character %q survived in %q", r.ID, c, v)
				}
			}
			if len(v) > maxShownText {
				t.Errorf("%s: shown text is %d bytes", r.ID, len(v))
			}
		}
	}
}
