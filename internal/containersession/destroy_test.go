package containersession

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func readFileT(t *testing.T, p string) []byte {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A session destroyed and declared again under the same name must not open the
// sealed bundle the old session left, whether or not the bundle file survived.
func TestRedeclaredSessionCannotOpenOldBundle(t *testing.T) {
	f := newFixture(t, false)
	f.seed(t)
	bundlePath := filepath.Join(f.store.Dir, "lane1.sealed")
	idPath := filepath.Join(f.store.Dir, "lane1.id")
	oldBundle := readFileT(t, bundlePath)
	oldID := readFileT(t, idPath)

	if err := f.store.Erase("lane1"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{bundlePath, idPath} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived erase: %v", filepath.Base(p), err)
		}
	}

	// The old bundle comes back (a failed removal, a restored copy) before the
	// new session has any credential: it must not open.
	if err := os.WriteFile(bundlePath, oldBundle, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Load("lane1"); !errors.Is(err, ErrCredential) {
		t.Fatalf("old bundle opened without an identity: err = %v", err)
	}

	// The re-declared session seals its own credential under a new identity.
	if err := f.store.Save("lane1", Bundle{"gh-token": []byte("new-token")}); err != nil {
		t.Fatal(err)
	}
	newID := readFileT(t, idPath)
	if string(newID) == string(oldID) {
		t.Fatal("re-declared session reused the old identity")
	}
	if b, err := f.store.Load("lane1"); err != nil || string(b["gh-token"]) != "new-token" || b["claude-oauth"] != nil {
		t.Fatalf("new bundle = %v, %v", b, err)
	}

	// The old bundle planted under the new identity still does not open.
	if err := os.WriteFile(bundlePath, oldBundle, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Load("lane1"); !errors.Is(err, ErrCredential) {
		t.Fatalf("old bundle opened under the new identity: err = %v", err)
	}
}

func TestIdentityIsStableAcrossSaves(t *testing.T) {
	f := newFixture(t, false)
	f.seed(t)
	idPath := filepath.Join(f.store.Dir, "lane1.id")
	first := readFileT(t, idPath)
	if info, _ := os.Stat(idPath); info.Mode().Perm() != 0o600 {
		t.Errorf("identity mode = %v", info.Mode().Perm())
	}
	f.seed(t)
	if string(readFileT(t, idPath)) != string(first) {
		t.Fatal("identity changed on a second save")
	}
	if err := os.WriteFile(idPath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Load("lane1"); !errors.Is(err, ErrCredential) {
		t.Fatalf("malformed identity err = %v", err)
	}
	if err := f.store.Save("lane1", Bundle{}); !errors.Is(err, ErrCredential) {
		t.Fatalf("save over malformed identity err = %v", err)
	}
}

// A bundle sealed before identities existed still opens, and the next save
// moves it under an identity.
func TestLegacyBundleOpensAndMigrates(t *testing.T) {
	f := newFixture(t, false)
	sealed, err := f.store.Sealer.Seal(sealContext("lane1", ""), []byte(`{"gh-token":"bGVnYWN5"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.store.Dir, "lane1.sealed"), sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := f.store.Load("lane1")
	if err != nil || string(b["gh-token"]) != "legacy" {
		t.Fatalf("legacy load = %v, %v", b, err)
	}
	if err := f.store.Save("lane1", b); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(f.store.Dir, "lane1.id")); err != nil {
		t.Fatalf("save did not create an identity: %v", err)
	}
	if b, err := f.store.Load("lane1"); err != nil || string(b["gh-token"]) != "legacy" {
		t.Fatalf("migrated load = %v, %v", b, err)
	}
	if _, err := f.store.Sealer.Unseal(sealContext("lane1", ""), readFileT(t, filepath.Join(f.store.Dir, "lane1.sealed"))); err == nil {
		t.Fatal("migrated bundle still opens under the legacy context")
	}
}

func TestDestroyErasesSessionAndCredentials(t *testing.T) {
	f := newFixture(t, false)
	f.seed(t)
	if _, err := f.r.Wake(context.Background(), f.decl); err != nil {
		t.Fatal(err)
	}
	runDir := f.runDir(t)
	if err := f.r.setSleepIntent("lane1", true); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Destroy(context.Background(), "lane1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.eng.containers["acesess-lane1"]; ok {
		t.Error("container survived destroy")
	}
	if _, ok := f.eng.volumes["acesess-lane1-home"]; ok {
		t.Error("volume survived destroy")
	}
	if HasMaterialized(runDir) {
		t.Error("run dir still holds secrets after destroy")
	}
	for _, p := range []string{
		filepath.Join(f.store.Dir, "lane1.sealed"), filepath.Join(f.store.Dir, "lane1.id"),
		f.r.ViewDir("lane1"), f.r.intentPath("lane1"),
	} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survived destroy: %v", p, err)
		}
	}
	if _, err := f.store.Load("lane1"); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("load after destroy err = %v", err)
	}
	if hits := walkContains(t, f.nodeDir, oauthSecret, ghSecret); len(hits) != 0 {
		t.Errorf("secrets left under the node dir: %v", hits)
	}
	// Destroy is repeatable on what is already gone.
	if err := f.r.Destroy(context.Background(), "lane1"); err != nil {
		t.Fatalf("second destroy: %v", err)
	}
	// The same name declared again starts with nothing from before.
	if _, err := f.r.Wake(context.Background(), f.decl); !errors.Is(err, ErrCredential) {
		t.Fatalf("wake after destroy without credentials err = %v", err)
	}
}

func TestDestroyNeverTouchesAForeignContainer(t *testing.T) {
	f := newFixture(t, false)
	f.seed(t)
	f.eng.containers["acesess-lane1"] = &fakeContainer{id: "x", state: "exited", labels: map[string]string{}}
	if err := f.r.Destroy(context.Background(), "lane1"); !errors.Is(err, ErrSpec) {
		t.Fatalf("destroy of a foreign container err = %v", err)
	}
	if _, ok := f.eng.containers["acesess-lane1"]; !ok {
		t.Error("foreign container removed")
	}
	if _, err := f.store.Load("lane1"); err != nil {
		t.Errorf("credentials erased on a refused destroy: %v", err)
	}
}
