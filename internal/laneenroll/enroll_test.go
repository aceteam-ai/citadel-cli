package laneenroll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

type fakeIssuer struct {
	grant Grant
	err   error
	calls int
}

func (f *fakeIssuer) Issue(_ context.Context, nodeID, lane string) (Grant, error) {
	f.calls++
	return f.grant, f.err
}

func fixtureService(store Store, issuer Issuer) Service {
	return Service{
		Snapshot: declaredsession.Snapshot{Sessions: []declaredsession.Declaration{{Name: "lane-a", Enabled: true}}},
		NodeID:   "node-1", Issuer: issuer, Store: store,
		Now: func() time.Time { return time.Unix(1000, 0) },
	}
}

func fixtureGrant() Grant {
	return Grant{Credential: []byte("fixture-secret-token-123456"), NodeID: "node-1", Lane: "lane-a", Tools: []string{"mcp", "session"}, RequestsPerMinute: 60, AccountLabel: "lane-account", HostApproved: true}
}

func TestEnrollRequiresApprovalAndSealsExactLaneGrant(t *testing.T) {
	store := FileStore{NodeDir: t.TempDir()}
	issuer := &fakeIssuer{grant: fixtureGrant()}
	service := fixtureService(store, issuer)
	if _, err := service.Enroll(context.Background(), "lane-a"); !errors.Is(err, ErrApprovalRequired) || issuer.calls != 0 {
		t.Fatalf("unapproved enrollment = %v, issuer calls = %d", err, issuer.calls)
	}
	if err := store.recordHostApproval(); err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Enroll(context.Background(), "lane-a")
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Present || receipt.Lane != "lane-a" || receipt.AccountLabel != "lane-account" || !receipt.EnrolledAt.Equal(time.Unix(1000, 0)) {
		t.Fatalf("wrong receipt: %+v", receipt)
	}
	if err := service.Preflight("lane-a"); err != nil {
		t.Fatalf("enrolled lane failed preflight: %v", err)
	}
	if err := service.Preflight("lane-b"); !errors.Is(err, ErrCredsMissing) {
		t.Fatalf("missing lane preflight = %v", err)
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("fixture-secret")) {
		t.Fatal("receipt exposed credential")
	}
	grantJSON, err := json.Marshal(fixtureGrant())
	if err != nil || bytes.Contains(grantJSON, []byte("fixture-secret")) {
		t.Fatal("grant exposed credential through JSON")
	}
	for _, path := range []string{"lane-credentials/lanes/lane-a.sealed", "lane-credentials/approval/host.sealed"} {
		ciphertext, err := os.ReadFile(filepath.Join(store.NodeDir, path))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(ciphertext, []byte("fixture-secret")) {
			t.Fatal("credential written in plaintext")
		}
	}
}

func TestEnrollRejectsBroadOrMismatchedGrantWithoutLeak(t *testing.T) {
	for name, mutate := range map[string]func(*Grant){
		"other node":         func(g *Grant) { g.NodeID = "node-2" },
		"other lane":         func(g *Grant) { g.Lane = "lane-b" },
		"broad tools":        func(g *Grant) { g.Tools = []string{"mcp", "admin"} },
		"missing tool":       func(g *Grant) { g.Tools = []string{"mcp"} },
		"no rate limit":      func(g *Grant) { g.RequestsPerMinute = 0 },
		"no server approval": func(g *Grant) { g.HostApproved = false },
		"secret label":       func(g *Grant) { g.AccountLabel = string(g.Credential) },
	} {
		t.Run(name, func(t *testing.T) {
			store := FileStore{NodeDir: t.TempDir()}
			if err := store.recordHostApproval(); err != nil {
				t.Fatal(err)
			}
			grant := fixtureGrant()
			mutate(&grant)
			_, err := fixtureService(store, &fakeIssuer{grant: grant}).Enroll(context.Background(), "lane-a")
			if !errors.Is(err, ErrInvalidGrant) || strings.Contains(err.Error(), "fixture-secret") {
				t.Fatalf("invalid grant error = %v", err)
			}
			if _, err := store.Load("lane-a"); !errors.Is(err, ErrCredsMissing) {
				t.Fatalf("invalid grant was persisted: %v", err)
			}
		})
	}
}

func TestUnavailableIssuerAndErrorsAreInertAndRedacted(t *testing.T) {
	store := FileStore{NodeDir: t.TempDir()}
	service := fixtureService(store, nil)
	if _, err := service.Enroll(context.Background(), "lane-a"); !errors.Is(err, ErrContractUnavailable) {
		t.Fatalf("unavailable issuer = %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.NodeDir, "lane-credential.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unavailable issuer created a key: %v", err)
	}
	if err := store.recordHostApproval(); err != nil {
		t.Fatal(err)
	}
	issuer := &fakeIssuer{err: errors.New("fixture-secret-token-123456")}
	if _, err := fixtureService(store, issuer).Enroll(context.Background(), "lane-a"); !errors.Is(err, ErrIssue) || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatalf("issuer error leaked: %v", err)
	}
}
