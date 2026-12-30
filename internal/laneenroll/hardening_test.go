package laneenroll

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/containersession"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

func approvedStore(t *testing.T) FileStore {
	t.Helper()
	store := FileStore{NodeDir: t.TempDir()}
	if err := store.recordHostApproval(); err != nil {
		t.Fatal(err)
	}
	return store
}

func enrollFixture(t *testing.T, store FileStore, lane, secret string) {
	t.Helper()
	grant := fixtureGrant()
	grant.Lane = lane
	grant.Credential = []byte(secret)
	service := fixtureService(store, &fakeIssuer{grant: grant})
	service.Snapshot = declaredsession.Snapshot{Sessions: []declaredsession.Declaration{{Name: "lane-a", Enabled: true}, {Name: "lane-b", Enabled: true}}}
	if _, err := service.Enroll(context.Background(), lane); err != nil {
		t.Fatalf("enroll %s: %v", lane, err)
	}
}

func lanePath(store FileStore, name string) string {
	return filepath.Join(store.NodeDir, storeDirName, "lanes", name+".sealed")
}

func TestGrantFormattingNeverShowsCredential(t *testing.T) {
	grant := fixtureGrant()
	nested := struct{ G Grant }{grant}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		for _, value := range []any{grant, &grant, nested, &nested, []Grant{grant}} {
			out := fmt.Sprintf(verb, value)
			if strings.Contains(out, "fixture-secret") || strings.Contains(out, fmt.Sprintf("%x", grant.Credential)) {
				t.Fatalf("%s rendered the credential: %s", verb, out)
			}
		}
	}
	if out := fmt.Sprint(grant); !strings.Contains(out, "lane-a") {
		t.Fatalf("redacted rendering lost the lane: %s", out)
	}
}

func TestSealedBlobCopiedBetweenLanesDoesNotOpen(t *testing.T) {
	store := approvedStore(t)
	enrollFixture(t, store, "lane-a", "fixture-secret-token-aaaaaa")
	raw, err := os.ReadFile(lanePath(store, "lane-a"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lanePath(store, "lane-b"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("lane-b"); !errors.Is(err, ErrCredsMissing) {
		t.Fatalf("copied blob opened as another lane: %v", err)
	}
	service := fixtureService(store, nil)
	if err := service.Preflight("lane-b"); !errors.Is(err, ErrCredsMissing) {
		t.Fatalf("copied blob passed preflight: %v", err)
	}
}

func TestApprovalAndLaneStoresUseDistinctSealingContexts(t *testing.T) {
	store := FileStore{NodeDir: t.TempDir()}
	lanes, err := store.sealed("lanes", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := lanes.Save("host", containersession.Bundle{"approved": []byte("1")}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.sealed("approval", true); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(lanePath(store, "host"))
	if err != nil {
		t.Fatal(err)
	}
	approval := filepath.Join(store.NodeDir, storeDirName, "approval", "host.sealed")
	if err := os.WriteFile(approval, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.HostApproved(); ok {
		t.Fatal("a blob sealed in the lane store was accepted as host approval")
	}
}

func TestReEnrollmentReplacesOnlySelectedLane(t *testing.T) {
	store := approvedStore(t)
	enrollFixture(t, store, "lane-a", "fixture-secret-token-aaaaaa")
	enrollFixture(t, store, "lane-b", "fixture-secret-token-bbbbbb")
	enrollFixture(t, store, "lane-a", "fixture-secret-token-cccccc")
	a, err := store.Load("lane-a")
	if err != nil || string(a.Credential) != "fixture-secret-token-cccccc" {
		t.Fatalf("lane-a not replaced: %v", err)
	}
	b, err := store.Load("lane-b")
	if err != nil || string(b.Credential) != "fixture-secret-token-bbbbbb" {
		t.Fatalf("lane-b changed by re-enrolling lane-a: %v", err)
	}
}

type fixedStore struct{ grant Grant }

func (fixedStore) HostApproved() (bool, error)  { return true, nil }
func (fixedStore) Save(string, Grant) error     { return nil }
func (f fixedStore) Load(string) (Grant, error) { return f.grant, nil }

func TestPreflightMismatchedNodeIsMissingAndWipesCredential(t *testing.T) {
	grant := fixtureGrant()
	buffer := grant.Credential
	service := Service{NodeID: "node-2", Store: fixedStore{grant: grant}}
	if err := service.Preflight("lane-a"); !errors.Is(err, ErrCredsMissing) {
		t.Fatalf("other node's grant passed preflight: %v", err)
	}
	if !bytes.Equal(buffer, make([]byte, len(buffer))) {
		t.Fatal("credential bytes were not wiped after a node mismatch")
	}
}

func TestCorruptOrOversizedBlobIsMissing(t *testing.T) {
	for name, content := range map[string][]byte{
		"corrupt":   []byte("not a sealed blob"),
		"empty":     {},
		"oversized": bytes.Repeat([]byte{'x'}, 2<<20),
	} {
		t.Run(name, func(t *testing.T) {
			store := approvedStore(t)
			enrollFixture(t, store, "lane-a", "fixture-secret-token-aaaaaa")
			if err := os.WriteFile(lanePath(store, "lane-a"), content, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Load("lane-a"); !errors.Is(err, ErrCredsMissing) {
				t.Fatalf("%s blob loaded: %v", name, err)
			}
		})
	}
}
