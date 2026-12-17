//go:build !windows

package botprofile

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// baseRequest is a valid MEETING_JOIN request for idA, which each test mutates.
func baseRequest(dir string) OpenRequest {
	return OpenRequest{
		NodeConfigDir: dir,
		Identity:      idA,
		Shares:        providerFor(idA),
		ChromiumMajor: 120,
		Purpose:       PurposeMeetingJoin,
		JobIdentityID: idA.IdentityID,
	}
}

// assertNoStore proves a refused OpenFor did not create the store, a node share
// or a sealed blob under dir.
func assertNoStore(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Lstat(Dir(dir)); !os.IsNotExist(err) {
		t.Fatalf("refused open created the store dir: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, DirName, "*.enc"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("refused open created blobs: %v", matches)
	}
}

func TestOpenForRefusedCasesCreateNothing(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := now
	liveReq := baseRequest("")
	liveReq.Purpose = PurposeBotSignIn
	live, err := newSignInSession(liveReq, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	expiredReq := baseRequest("")
	expiredReq.Purpose = PurposeBotSignIn
	expiredReq.SignInLifetime = MaxSignInLifetime
	expired, err := newSignInSession(expiredReq, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	clock = now.Add(MaxSignInLifetime + time.Second)
	otherIdentity := Identity{OrgID: "org-1", IdentityID: "ident-b"}

	mismatch := baseRequest("")
	mismatch.Purpose = PurposeBotSignIn
	mismatch.SignIn = live
	mismatch.Identity = otherIdentity

	cases := map[string]OpenRequest{
		"no purpose": {NodeConfigDir: "", Identity: idA, Shares: providerFor(idA), ChromiumMajor: 120},
		"generic purpose": {NodeConfigDir: "", Identity: idA, Shares: providerFor(idA), ChromiumMajor: 120,
			Purpose: "cobrowse", JobIdentityID: idA.IdentityID},
		"meeting join without job identity": {NodeConfigDir: "", Identity: idA, Shares: providerFor(idA), ChromiumMajor: 120,
			Purpose: PurposeMeetingJoin},
		"meeting join naming another identity": {NodeConfigDir: "", Identity: idA, Shares: providerFor(idA), ChromiumMajor: 120,
			Purpose: PurposeMeetingJoin, JobIdentityID: idB.IdentityID},
		"bot sign in without a session": {NodeConfigDir: "", Identity: idA, Shares: providerFor(idA), ChromiumMajor: 120,
			Purpose: PurposeBotSignIn},
		"bot sign in with another identity's session": mismatch,
		"expired bot sign in": {NodeConfigDir: "", Identity: idA, Shares: providerFor(idA), ChromiumMajor: 120,
			Purpose: PurposeBotSignIn, SignIn: expired},
	}

	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			req.NodeConfigDir = dir
			if _, err := OpenFor(context.Background(), req); !errors.Is(err, ErrBotProfileRestricted) {
				t.Fatalf("want ErrBotProfileRestricted, got %v", err)
			}
			assertNoStore(t, dir)
		})
	}
}

func TestAuthorizeMeetingJoinNeedsTheJobIdentity(t *testing.T) {
	req := baseRequest(t.TempDir())
	if err := Authorize(req); err != nil {
		t.Fatalf("matching job identity refused: %v", err)
	}
	req.JobIdentityID = ""
	if err := Authorize(req); !errors.Is(err, ErrBotProfileRestricted) {
		t.Fatalf("empty job identity: want ErrBotProfileRestricted, got %v", err)
	}
	req.JobIdentityID = idB.IdentityID
	if err := Authorize(req); !errors.Is(err, ErrBotProfileRestricted) {
		t.Fatalf("mismatched job identity: want ErrBotProfileRestricted, got %v", err)
	}
}

func TestAuthorizeUnknownPurposeRefused(t *testing.T) {
	req := baseRequest(t.TempDir())
	for _, purpose := range []Purpose{"", "cobrowse", "meeting", "huddle", "BOT_PROBE"} {
		req.Purpose = purpose
		if err := Authorize(req); !errors.Is(err, ErrBotProfileRestricted) {
			t.Fatalf("purpose %q: want ErrBotProfileRestricted, got %v", purpose, err)
		}
	}
}

// TestAuthorizeBotProbeRefused: a bot_probe purpose is a bare assertion, so it
// opens no identity, including one the probe does not own, and OpenFor creates
// nothing for it.
func TestAuthorizeBotProbeRefused(t *testing.T) {
	for _, id := range []Identity{idA, {OrgID: "org-1", IdentityID: "ident-b"}} {
		dir := t.TempDir()
		req := baseRequest(dir)
		req.Identity = id
		req.Shares = providerFor(id)
		req.Purpose = PurposeBotProbe
		for _, jobID := range []string{"", id.IdentityID} {
			req.JobIdentityID = jobID
			if err := Authorize(req); !errors.Is(err, ErrBotProfileRestricted) {
				t.Fatalf("bot_probe for %s (job id %q): want ErrBotProfileRestricted, got %v", id.IdentityID, jobID, err)
			}
			if _, err := OpenFor(context.Background(), req); !errors.Is(err, ErrBotProfileRestricted) {
				t.Fatalf("OpenFor bot_probe for %s: want ErrBotProfileRestricted, got %v", id.IdentityID, err)
			}
			assertNoStore(t, dir)
		}
	}
}

// TestNoExportedSignInSessionMinter: only code in this package may mint a
// bot_sign_in session, so no exported function or method may return one.
// Otherwise any caller, including an agent-driven path, could open a profile
// as bot_sign_in.
func TestNoExportedSignInSessionMinter(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || !fn.Name.IsExported() || fn.Type.Results == nil {
					continue
				}
				for _, result := range fn.Type.Results.List {
					if strings.Contains(types.ExprString(result.Type), "SignInSession") {
						t.Errorf("%s: exported %s returns a SignInSession", name, fn.Name.Name)
					}
				}
			}
		}
	}
}

func TestOpenForLiveSignInSucceeds(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	req := baseRequest(dir)
	req.Purpose = PurposeBotSignIn
	req.JobIdentityID = ""
	s, err := newSignInSession(req, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	req.SignIn = s
	h, err := OpenFor(context.Background(), req)
	if err != nil {
		t.Fatalf("live human bot_sign_in refused: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSignInSessionHumanOnly(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	req := baseRequest("")
	req.Purpose = PurposeBotSignIn
	s, err := newSignInSession(req, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CheckAction(ActorHuman); err != nil {
		t.Fatalf("human refused: %v", err)
	}
	for _, actor := range []Actor{ActorAgent, "", "agent", "node", "admin"} {
		if err := s.CheckAction(actor); !errors.Is(err, ErrBotProfileRestricted) {
			t.Fatalf("actor %q: want ErrBotProfileRestricted, got %v", actor, err)
		}
	}
}

func TestSignInSessionExpires(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := now
	req := baseRequest("")
	req.Purpose = PurposeBotSignIn
	req.SignInLifetime = time.Minute
	s, err := newSignInSession(req, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	if s.Expired() || s.CheckAction(ActorHuman) != nil {
		t.Fatal("fresh session refused")
	}
	if !s.Deadline().Equal(now.Add(time.Minute)) {
		t.Fatalf("deadline %v", s.Deadline())
	}
	clock = now.Add(time.Minute)
	if !s.Expired() {
		t.Fatal("session did not expire at its deadline")
	}
	if err := s.CheckAction(ActorHuman); !errors.Is(err, ErrBotProfileRestricted) {
		t.Fatalf("expired human action: want ErrBotProfileRestricted, got %v", err)
	}
}

func TestSignInSessionLifetimeCap(t *testing.T) {
	now := func() time.Time { return time.Unix(1_700_000_000, 0) }
	req := baseRequest("")
	req.Purpose = PurposeBotSignIn

	req.SignInLifetime = MaxSignInLifetime + time.Second
	if _, err := newSignInSession(req, now); !errors.Is(err, ErrSignInLifetime) {
		t.Fatalf("over-cap lifetime: want ErrSignInLifetime, got %v", err)
	}
	req.SignInLifetime = -time.Second
	if _, err := newSignInSession(req, now); !errors.Is(err, ErrSignInLifetime) {
		t.Fatalf("negative lifetime: want ErrSignInLifetime, got %v", err)
	}
	req.SignInLifetime = 0
	s, err := newSignInSession(req, now)
	if err != nil {
		t.Fatal(err)
	}
	if s.Lifetime() != DefaultSignInLifetime {
		t.Fatalf("default lifetime %v", s.Lifetime())
	}
	req.SignInLifetime = MaxSignInLifetime
	if _, err := newSignInSession(req, now); err != nil {
		t.Fatalf("lifetime at the cap refused: %v", err)
	}
}

func TestNewSignInSessionRequiresBotSignInPurpose(t *testing.T) {
	for _, purpose := range []Purpose{"", PurposeMeetingJoin, PurposeBotProbe, "cobrowse"} {
		req := baseRequest("")
		req.Purpose = purpose
		if _, err := newSignInSession(req, nil); !errors.Is(err, ErrBotProfileRestricted) {
			t.Fatalf("purpose %q: want ErrBotProfileRestricted, got %v", purpose, err)
		}
	}
}

func TestIsProfileName(t *testing.T) {
	for _, name := range []string{idA.ProfileName(), "bot-ident-b", "bot-a"} {
		if !IsProfileName(name) {
			t.Fatalf("%q not recognised as a bot profile name", name)
		}
	}
	for _, name := range []string{"", "bot-", "bot-BAD", "bot-ident-a.enc", "my-account", "botprofile"} {
		if IsProfileName(name) {
			t.Fatalf("%q wrongly recognised as a bot profile name", name)
		}
	}
}

func TestRestrictGenericCobrowse(t *testing.T) {
	cfg := t.TempDir()
	old := ConfigDirs
	ConfigDirs = func() []string { return []string{cfg} }
	t.Cleanup(func() { ConfigDirs = old })

	for _, profile := range []string{idA.ProfileName(), "bot-ident-b"} {
		if err := RestrictGenericCobrowse(profile); !errors.Is(err, ErrBotProfileRestricted) {
			t.Fatalf("bot profile name %q: want ErrBotProfileRestricted, got %v", profile, err)
		}
	}
	for _, profile := range []string{
		Dir(cfg),
		filepath.Join(Dir(cfg), "bot-ident-a.enc"),
		filepath.Join(cfg, DirName, "nested", "profile"),
	} {
		if err := RestrictGenericCobrowse(profile); !errors.Is(err, ErrBotProfileRestricted) {
			t.Fatalf("store path %q: want ErrBotProfileRestricted, got %v", profile, err)
		}
	}
	for _, profile := range []string{"", "my-account", filepath.Join(cfg, "cobrowse-profile"), filepath.Join(t.TempDir(), "throwaway")} {
		if err := RestrictGenericCobrowse(profile); err != nil {
			t.Fatalf("ordinary profile %q refused: %v", profile, err)
		}
	}
}

func TestRestrictGenericCobrowseRelativeStoreName(t *testing.T) {
	cfg := t.TempDir()
	old := ConfigDirs
	ConfigDirs = func() []string { return []string{cfg} }
	t.Cleanup(func() { ConfigDirs = old })
	t.Chdir(cfg)

	for _, name := range []string{DirName, strings.ToUpper(DirName)} {
		if err := RestrictGenericCobrowse(name); !errors.Is(err, ErrBotProfileRestricted) {
			t.Fatalf("relative store name %q: want ErrBotProfileRestricted, got %v", name, err)
		}
	}
	if err := RestrictGenericCobrowse("ordinary-profile"); err != nil {
		t.Fatalf("ordinary relative profile refused: %v", err)
	}
}
