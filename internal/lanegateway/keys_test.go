package lanegateway

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/laneenroll"
)

func enrolled(t *testing.T, lane string) (SealedKeys, string) {
	t.Helper()
	dir := t.TempDir()
	store := laneenroll.FileStore{NodeDir: dir}
	err := store.Save(lane, laneenroll.Grant{
		Credential: []byte(realKey), NodeID: "node-1", Lane: lane, Tools: []string{"mcp", "session"},
		RequestsPerMinute: 60, AccountLabel: "acct", HostApproved: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return SealedKeys{Store: store}, dir
}

func TestSealedKeysReadsTheKeyTheEnrollFlowStored(t *testing.T) {
	keys, dir := enrolled(t, "lane-a-key")
	got, err := keys.LaneKey("lane-a-key")
	if err != nil || string(got) != realKey {
		t.Fatalf("key = %q, %v", got, err)
	}
	if _, err := keys.LaneKey("other-lane"); err == nil {
		t.Fatal("a key was returned for a lane nothing enrolled")
	}
	// The key is in no file under the node directory, in the clear.
	n := 0
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		n++
		b, _ := os.ReadFile(p)
		if bytes.Contains(b, []byte(realKey)) {
			t.Errorf("%s holds the key in the clear", p)
		}
		return nil
	})
	if n < 2 {
		t.Fatalf("expected the key file and a sealed bundle, found %d files", n)
	}
	// The store paths cover both the key file and the bundle directory.
	if len(keys.Paths()) != 2 {
		t.Fatalf("paths = %v", keys.Paths())
	}
	for _, p := range keys.Paths() {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("reported path %s does not exist: %v", p, err)
		}
	}
}

func TestSealedKeysSealedFilesArePrivate(t *testing.T) {
	_, dir := enrolled(t, "lane-a-key")
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return nil
		}
		fi, _ := d.Info()
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is group or world accessible (%v)", p, fi.Mode())
		}
		return nil
	})
}
