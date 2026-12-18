//go:build !windows

package serve

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestLoadDefinitionsAcceptsOnlyWhatTheNodeAllows(t *testing.T) {
	f := newFixture(t, nil)
	defs, refused := LoadDefinitions(f.dir, testIdentity, f.settings)
	if len(defs) != 1 || len(refused) != 0 || defs[0].Compiled.Digest != f.pack || defs[0].Sources[0].RealPath == "" {
		t.Fatalf("valid definition did not load: %+v %+v", defs, refused)
	}
	cases := []struct {
		name   string
		id     Identity
		mutate func(t *testing.T, f *fixture)
		reason string
	}{
		{"organization", Identity{OrganizationID: "00000000-0000-4000-8000-000000000009", NodeID: testNode}, nil, "organization_mismatch"},
		{"node", Identity{OrganizationID: testOrg, NodeID: "42"}, nil, "node_mismatch"},
		{"unknown node", Identity{OrganizationID: testOrg}, nil, "enrollment_node_unknown"},
		{"unknown org", Identity{NodeID: testNode}, nil, "enrollment_organization_unknown"},
		{"path", testIdentity, func(t *testing.T, f *fixture) { f.settings.AllowedPaths = []string{"/nonexistent-allowlist/"} }, "path_not_allowed"},
		{"exact path", testIdentity, func(t *testing.T, f *fixture) {
			f.settings.AllowedPaths = []string{filepath.Join(f.logDir, "other.log")}
		}, "path_not_allowed"},
		{"symlink escape", testIdentity, func(t *testing.T, f *fixture) {
			// Lexically inside the allowlisted directory, really outside it.
			link := filepath.Join(f.logDir, "link")
			if err := os.Symlink(t.TempDir(), link); err != nil {
				t.Fatal(err)
			}
			writeDefinition(t, f.dir, "synthetic-auth", f.pack, []map[string]any{fileSource("auth", filepath.Join(link, "auth.log"))}, nil)
		}, "path_not_allowed"},
		{"bind", testIdentity, func(t *testing.T, f *fixture) {
			s := syslogSourceDef("udp", "syslog_udp", 5514)
			s["bind"] = "192.0.2.10"
			writeDefinition(t, f.dir, "synthetic-auth", f.pack, []map[string]any{s}, nil)
		}, "bind_not_allowed"},
		{"pack missing", testIdentity, func(t *testing.T, f *fixture) {
			if err := os.RemoveAll(filepath.Join(f.dir, packsDir)); err != nil {
				t.Fatal(err)
			}
		}, "pack_missing"},
		{"pack digest", testIdentity, func(t *testing.T, f *fixture) {
			other := writePack(t, t.TempDir(), map[string]string{"each_failure": testRules["each_failure"]})
			writeDefinition(t, f.dir, "synthetic-auth", other, []map[string]any{fileSource("auth", f.logPath)}, nil)
		}, "pack_missing"},
		{"file name", testIdentity, func(t *testing.T, f *fixture) {
			if err := os.Rename(filepath.Join(f.dir, definitionsDir, "synthetic-auth.json"), filepath.Join(f.dir, definitionsDir, "other.json")); err != nil {
				t.Fatal(err)
			}
		}, "file_name_mismatch"},
		{"damaged", testIdentity, func(t *testing.T, f *fixture) {
			if err := os.WriteFile(filepath.Join(f.dir, definitionsDir, "synthetic-auth.json"), []byte(`{"organization_id":"x"}`), 0600); err != nil {
				t.Fatal(err)
			}
		}, "invalid_definition"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, nil)
			if c.mutate != nil {
				c.mutate(t, f)
			}
			defs, refused := LoadDefinitions(f.dir, c.id, f.settings)
			if len(defs) != 0 || len(refused) != 1 || refused[0].Reason != c.reason {
				t.Fatalf("got %+v %+v, want refusal %s", defs, refused, c.reason)
			}
		})
	}
}

func TestLoadDefinitionsRefusesASecondListenerOnOnePort(t *testing.T) {
	f := newFixture(t, nil)
	writeDefinition(t, f.dir, "a", f.pack, []map[string]any{syslogSourceDef("s", "syslog_tcp", 5514)}, nil)
	writeDefinition(t, f.dir, "b", f.pack, []map[string]any{syslogSourceDef("s", "syslog_tcp", 5514)}, nil)
	defs, refused := LoadDefinitions(f.dir, testIdentity, f.settings)
	if len(defs) != 2 || len(refused) != 1 || refused[0].File != "b.json" || refused[0].Reason != "port_in_use" {
		t.Fatalf("got %d loaded, refused %+v", len(defs), refused)
	}
}

func TestLoadDefinitionsRefusesDuplicateListenersWithinOneDefinition(t *testing.T) {
	f := newFixture(t, nil)
	writeDefinition(t, f.dir, "synthetic-auth", f.pack, []map[string]any{
		syslogSourceDef("first", "syslog_tcp", 5514),
		syslogSourceDef("second", "syslog_tcp", 5514),
	}, nil)
	defs, refused := LoadDefinitions(f.dir, testIdentity, f.settings)
	if len(defs) != 0 || len(refused) != 1 || refused[0].Reason != "port_in_use" {
		t.Fatalf("got %d loaded, refused %+v", len(defs), refused)
	}
}

func TestHasDefinitions(t *testing.T) {
	dir := t.TempDir()
	if HasDefinitions(dir) {
		t.Fatal("empty store reported a definition")
	}
	f := newFixture(t, nil)
	if !HasDefinitions(f.dir) {
		t.Fatal("definition not seen")
	}
}
