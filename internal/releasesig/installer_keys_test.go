package releasesig

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The bootstrap installers cannot import this package, so each carries its
// own copy of the trusted key set between these markers. A rotation must
// change every copy together with trustedKeys; this test fails until it does.
// scripts/test_release_install_signature.py runs the installers themselves
// against overlapping, unknown and retired keys.
var bootstrapInstallers = []string{
	"scripts/install.sh",
	"install.sh",
	"packer/scripts/04-citadel.sh",
	"install.ps1",
	"scripts/citadel.ps1",
}

const (
	installerKeysBegin = "# BEGIN RELEASE KEYS"
	installerKeysEnd   = "# END RELEASE KEYS"
)

// ed25519SPKIPrefix is the DER SubjectPublicKeyInfo header for a raw Ed25519
// key; the shell installers hand OpenSSL that form.
var ed25519SPKIPrefix = []byte{0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00}

var (
	shellKeyEntry      = regexp.MustCompile(`(?m)^ *([0-9a-f]{16})\) printf '%s\\n' '([A-Za-z0-9+/=]+)' ;;$`)
	powershellKeyEntry = regexp.MustCompile(`(?m)^ *'([0-9a-f]{16})' \{ return '([A-Za-z0-9+/=]+)' \}$`)
	anyKeyID           = regexp.MustCompile(`\b[0-9a-f]{16}\b`)
)

func installerKeys(t *testing.T, path, source string) map[string]string {
	t.Helper()
	if strings.Count(source, installerKeysBegin) != 1 || strings.Count(source, installerKeysEnd) != 1 {
		t.Fatalf("%s: want exactly one release key table", path)
	}
	start := strings.Index(source, installerKeysBegin)
	end := strings.Index(source, installerKeysEnd)
	if end <= start {
		t.Fatalf("%s: release key table markers out of order", path)
	}
	block := source[start:end]
	keys := map[string]string{}
	add := func(id, raw string) {
		if _, dup := keys[id]; dup {
			t.Errorf("%s: duplicate key id %s", path, id)
		}
		keys[id] = raw
	}
	for _, m := range shellKeyEntry.FindAllStringSubmatch(block, -1) {
		spki, err := base64.StdEncoding.DecodeString(m[2])
		if err != nil || len(spki) != len(ed25519SPKIPrefix)+32 || !bytes.HasPrefix(spki, ed25519SPKIPrefix) {
			t.Errorf("%s: key %s is not an Ed25519 SPKI", path, m[1])
			continue
		}
		add(m[1], base64.StdEncoding.EncodeToString(spki[len(ed25519SPKIPrefix):]))
	}
	for _, m := range powershellKeyEntry.FindAllStringSubmatch(block, -1) {
		add(m[1], m[2])
	}
	if n := len(anyKeyID.FindAllString(block, -1)); n != len(keys) {
		t.Errorf("%s: release key table has %d key ids but %d parseable entries", path, n, len(keys))
	}
	return keys
}

func TestBootstrapInstallerKeysMatchCompiledSet(t *testing.T) {
	want := map[string]string{}
	for _, k := range trustedKeys {
		want[k.ID] = base64.StdEncoding.EncodeToString(k.PublicKey)
	}
	for _, path := range bootstrapInstallers {
		raw, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		got := installerKeys(t, path, string(raw))
		if !sameKeys(got, want) {
			t.Errorf("%s: release keys %v, want trustedKeys %v", path, sortedIDs(got), sortedIDs(want))
		}
		// A trusted id must appear only in the table, not in a second
		// hardcoded check that would refuse the other key during overlap.
		for id := range want {
			if n := strings.Count(string(raw), id); n != 1 {
				t.Errorf("%s: key id %s appears %d times, want 1", path, id, n)
			}
		}
	}
}

func sameKeys(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for id, key := range a {
		if b[id] != key {
			return false
		}
	}
	return true
}

func sortedIDs(m map[string]string) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
