package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/update"
)

type fakeLocalReleaseChecker struct {
	checks, verifies int
	release          *update.Release
	verifyErr        error
}

func (f *fakeLocalReleaseChecker) CheckForUpdate() (*update.Release, error) {
	f.checks++
	return f.release, nil
}

func (f *fakeLocalReleaseChecker) VerifyReleaseSignature(*update.Release) error {
	f.verifies++
	return f.verifyErr
}

func localUpdateFixture(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "local")
	old := localStateDir
	localStateDir = func() string { return dir }
	t.Cleanup(func() { localStateDir = old })
}

func TestLocalSignedUpdateCheckDailyAndOff(t *testing.T) {
	localUpdateFixture(t)
	checker := &fakeLocalReleaseChecker{release: &update.Release{TagName: "v9.0.0"}}
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	if err := checkLocalSignedUpdate(context.Background(), checker, now); err != nil {
		t.Fatal(err)
	}
	if checker.checks != 1 || checker.verifies != 1 {
		t.Fatalf("calls = %d checks, %d verifies", checker.checks, checker.verifies)
	}
	state, err := readLocalUpdateState()
	if err != nil || !state.Enabled || state.LastSeenVersion != "v9.0.0" || !state.LastCheck.Equal(now) {
		t.Fatalf("state = %+v, %v", state, err)
	}
	if err := checkLocalSignedUpdate(context.Background(), checker, now.Add(23*time.Hour)); err != nil || checker.checks != 1 {
		t.Fatalf("early check = %v, calls %d", err, checker.checks)
	}
	if err := setLocalUpdateEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := checkLocalSignedUpdate(context.Background(), checker, now.Add(25*time.Hour)); err != nil || checker.checks != 1 {
		t.Fatalf("disabled check = %v, calls %d", err, checker.checks)
	}
	state, _ = readLocalUpdateState()
	if state.LastSeenVersion != "" || localUpdateStatePath() != filepath.Join(localStateDir(), "updates", "update-check.json") {
		t.Fatalf("disabled state = %+v", state)
	}
	if err := setLocalUpdateEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := checkLocalSignedUpdate(context.Background(), checker, now.Add(25*time.Hour)); err != nil || checker.checks != 2 {
		t.Fatalf("reenabled check = %v, calls %d", err, checker.checks)
	}
}

func TestLocalSignedUpdateRefusesUnverifiedOrCorruptState(t *testing.T) {
	localUpdateFixture(t)
	checker := &fakeLocalReleaseChecker{release: &update.Release{TagName: "v9.0.0"}, verifyErr: errors.New("bad signature")}
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	if err := checkLocalSignedUpdate(context.Background(), checker, now); err == nil {
		t.Fatal("unverified release was accepted")
	}
	state, err := readLocalUpdateState()
	if err != nil || state.LastSeenVersion != "" {
		t.Fatalf("unverified release was offered: %+v, %v", state, err)
	}
	if err := os.WriteFile(localUpdateStatePath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := platform.SecurePrivateFile(localUpdateStatePath()); err != nil {
		t.Fatal(err)
	}
	if err := checkLocalSignedUpdate(context.Background(), checker, now.Add(48*time.Hour)); err == nil || checker.checks != 1 {
		t.Fatalf("corrupt state caused network call: %v, calls %d", err, checker.checks)
	}
}

func TestLocalUpdateStateUsesPrivateChildOfSharedParent(t *testing.T) {
	localUpdateFixture(t)
	if err := os.MkdirAll(localStateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(localStateDir(), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := setLocalUpdateEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := platform.ValidatePrivateDir(localUpdateStateDir()); err != nil {
		t.Fatalf("update state directory is not private: %v", err)
	}
	if state, err := readLocalUpdateState(); err != nil || state.Enabled {
		t.Fatalf("off preference was lost: %+v, %v", state, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Remove(localUpdateStatePath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(localUpdateStateDir(), 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalUpdateState(); err == nil {
		t.Fatal("untrusted state directory silently restored the default")
	}
}
