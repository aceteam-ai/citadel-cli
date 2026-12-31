package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPermissionExpiryLiveReadsAndOfflineRevert(t *testing.T) {
	for _, surface := range []string{"browser", "desktop", "files", "console", "shell", "container_host"} {
		t.Run(surface, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Now()
			deadline := now.Add(2 * time.Minute)
			p := DefaultPermissions()
			p.CobrowsePublicOnly = true
			if err := p.SetSurface(surface, true, &deadline); err != nil {
				t.Fatal(err)
			}
			if err := SavePermissions(dir, p); err != nil {
				t.Fatal(err)
			}
			if !*LoadPermissions(dir).expiringSurfaces()[surface] {
				t.Fatal("unexpired grant refused")
			}
			// Simulate a worker starting after the deadline without a sweep yet.
			past := now.Add(-time.Minute)
			if err := p.SetSurface(surface, true, &past); err != nil {
				t.Fatal(err)
			}
			if err := SavePermissions(dir, p); err != nil {
				t.Fatal(err)
			}
			strict, err := LoadPermissionsStrict(dir)
			if err != nil {
				t.Fatal(err)
			}
			if *strict.expiringSurfaces()[surface] || *LoadPermissions(dir).expiringSurfaces()[surface] {
				t.Fatal("expired grant admitted before file rewrite")
			}
			if err := RevertExpiredPermissions(dir, now); err != nil {
				t.Fatal(err)
			}
			raw, err := loadPermissionsRaw(dir)
			if err != nil {
				t.Fatal(err)
			}
			if *raw.expiringSurfaces()[surface] || !raw.CobrowsePublicOnly || len(raw.ExpiresAt) != 0 {
				t.Fatalf("offline expiry was not persisted or changed unrelated policy: %+v", raw)
			}
		})
	}
}

func TestPermissionExpiryReplacementAndDisable(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(time.Hour)
	newDeadline := old.Add(24 * time.Hour)
	for _, deadline := range []*time.Time{&old, &newDeadline, nil} {
		p, err := UpdatePermissions(dir, func(p *Permissions) error { return p.SetSurface("shell", true, deadline) })
		if err != nil {
			t.Fatal(err)
		}
		if !p.Shell {
			t.Fatal("re-enable refused")
		}
		got, ok := LoadPermissions(dir).ExpiresAt["shell"]
		if (deadline == nil && ok) || (deadline != nil && (!ok || !got.Equal(*deadline))) {
			t.Fatal("deadline not replaced")
		}
	}
	if _, err := UpdatePermissions(dir, func(p *Permissions) error { return p.SetSurface("shell", true, &old) }); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdatePermissions(dir, func(p *Permissions) error { return p.SetSurface("shell", false, &newDeadline) }); err != nil {
		t.Fatal(err)
	}
	if p := LoadPermissions(dir); p.Shell || len(p.ExpiresAt) != 0 {
		t.Fatal("disable did not clear expiry")
	}
	if err := RevertExpiredPermissions(dir, newDeadline.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if LoadPermissions(dir).Shell {
		t.Fatal("obsolete deadline resurrected disabled grant")
	}
}

func TestPermissionExpirySweepWaitsForRenewal(t *testing.T) {
	dir := t.TempDir()
	oldDeadline := time.Now().Add(-time.Hour)
	newDeadline := time.Now().Add(time.Hour)
	p := DefaultPermissions()
	if err := p.SetSurface("shell", true, &oldDeadline); err != nil {
		t.Fatal(err)
	}
	if err := SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	updated := make(chan error, 1)
	go func() {
		_, err := UpdatePermissions(dir, func(p *Permissions) error {
			close(entered)
			<-release
			return p.SetSurface("shell", true, &newDeadline)
		})
		updated <- err
	}()
	<-entered
	swept := make(chan error, 1)
	go func() { swept <- RevertExpiredPermissions(dir, time.Now()) }()
	select {
	case err := <-swept:
		close(release)
		<-updated
		t.Fatalf("sweep did not wait for the renewal transaction: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
	if err := <-swept; err != nil {
		t.Fatal(err)
	}
	if p := LoadPermissions(dir); !p.Shell || !p.ExpiresAt["shell"].Equal(newDeadline) {
		t.Fatal("expiry sweep overwrote renewal")
	}
}

func TestPermissionExpiryWatcherAuditsAndPersists(t *testing.T) {
	dir := t.TempDir()
	p := DefaultPermissions()
	deadline := time.Now().Add(100 * time.Millisecond)
	if err := p.SetSurface("shell", true, &deadline); err != nil {
		t.Fatal(err)
	}
	if err := SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	var audit bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&audit)
	defer log.SetOutput(previous)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); WatchPermissionExpiries(ctx, dir) }()
	defer func() { cancel(); <-done }()
	end := time.Now().Add(3 * time.Second)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, permissionsFile))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "shell: false") && !strings.Contains(string(raw), "expires_at:") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("worker did not persist expiry")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if !strings.Contains(audit.String(), "[permission] audit shell=off actor=expiry") {
		t.Fatalf("missing expiry audit: %s", audit.String())
	}
}

func TestPermissionExpiryLegacyBrowserInheritsDesktopDeadline(t *testing.T) {
	dir := t.TempDir()
	data := "desktop: true\nexpires_at:\n  desktop: 2020-01-01T00:00:00Z\n"
	if err := os.WriteFile(filepath.Join(dir, permissionsFile), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPermissionsStrict(dir)
	if err != nil || p.Desktop || p.Browser || p.BrowserInherited {
		t.Fatalf("expired legacy desktop grant became a browser grant: %+v %v", p, err)
	}
	if err := RevertExpiredPermissions(dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdatePermissions(dir, func(p *Permissions) error {
		return p.SetSurface("desktop", true, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if p := LoadPermissions(dir); p.Browser || p.BrowserInherited {
		t.Fatalf("desktop renewal restored expired Browser grant: %+v", p)
	}
	// A separately supplied Browser deadline must never be extended by the
	// Desktop compatibility fallback, including an already-expired deadline.
	data = "desktop: true\nexpires_at:\n  desktop: 2035-01-01T00:00:00Z\n  browser: 2020-01-01T00:00:00Z\n"
	if err := os.WriteFile(filepath.Join(dir, permissionsFile), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	p, err = LoadPermissionsStrict(dir)
	if err != nil || !p.Desktop || p.Browser || p.BrowserInherited {
		t.Fatalf("legacy fallback extended Browser expiry: %+v %v", p, err)
	}
	if _, err := UpdatePermissions(dir, func(p *Permissions) error {
		p.Services = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if p := LoadPermissions(dir); p.Browser {
		t.Fatal("unrelated save resurrected expired Browser grant")
	}
	if _, err := UpdatePermissions(dir, func(p *Permissions) error {
		return p.SetSurface("desktop", true, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if p := LoadPermissions(dir); p.Browser || p.BrowserInherited {
		t.Fatalf("desktop renewal restored separately expired Browser grant: %+v", p)
	}
}

func TestLegacyDesktopDisableRevokesInheritedBrowserAcrossSaves(t *testing.T) {
	for _, saveFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("unrelated_save_%t", saveFirst), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, permissionsFile), []byte("desktop: true\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if saveFirst {
				if _, err := UpdatePermissions(dir, func(p *Permissions) error {
					p.Services = false
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if p := LoadPermissions(dir); !p.Desktop || !p.Browser || !p.BrowserInherited {
				t.Fatalf("legacy browser grant not linked: %+v", p)
			}
			if _, err := UpdatePermissions(dir, func(p *Permissions) error {
				return p.SetSurface("desktop", false, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if p := LoadPermissions(dir); p.Desktop || p.Browser || p.BrowserInherited {
				t.Fatalf("desktop disable left inherited browser enabled: %+v", p)
			}
			if _, err := UpdatePermissions(dir, func(p *Permissions) error {
				return p.SetSurface("desktop", true, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if p := LoadPermissions(dir); !p.Desktop || p.Browser || p.BrowserInherited {
				t.Fatalf("desktop-only enable restored inherited browser: %+v", p)
			}
			// An explicit Browser grant is independent of later Desktop changes.
			if _, err := UpdatePermissions(dir, func(p *Permissions) error {
				return p.SetSurface("browser", true, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := UpdatePermissions(dir, func(p *Permissions) error {
				return p.SetSurface("desktop", true, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := UpdatePermissions(dir, func(p *Permissions) error {
				return p.SetSurface("desktop", false, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if p := LoadPermissions(dir); !p.Browser || p.BrowserInherited {
				t.Fatalf("explicit browser grant was not independent: %+v", p)
			}
		})
	}
}

func TestLegacyBrowserWithoutDesktopDoesNotInheritFutureEnable(t *testing.T) {
	for _, data := range []string{
		"desktop: false\n",
		"desktop: false\nbrowser: false\nbrowser_inherited: true\n",
	} {
		t.Run(strings.ReplaceAll(strings.TrimSpace(data), "\n", ","), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, permissionsFile), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := UpdatePermissions(dir, func(p *Permissions) error {
				if p.Browser || p.BrowserInherited {
					t.Fatalf("inactive legacy policy inherited Browser: %+v", p)
				}
				return p.SetSurface("desktop", true, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if p := LoadPermissions(dir); !p.Desktop || p.Browser || p.BrowserInherited {
				t.Fatalf("desktop-only enable granted Browser: %+v", p)
			}
		})
	}
}

func TestLegacySetupPostureBrowserSurvivesPostureDisable(t *testing.T) {
	dir := t.TempDir()
	data := "desktop: false\nsetup_posture: cobrowse_only\n"
	if err := os.WriteFile(filepath.Join(dir, permissionsFile), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPermissionsStrict(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Browser || p.BrowserInherited {
		t.Fatalf("setup posture Browser policy was not independent: %+v", p)
	}
	p.SetupPosture = ""
	if err := SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	if p := LoadPermissions(dir); !p.Browser || p.BrowserInherited {
		t.Fatalf("posture disable revoked Browser: %+v", p)
	}
}

func TestPermissionExpiryMalformedFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	data := []byte("shell: true\nexpires_at:\n  shell: tomorrow\n")
	if err := os.WriteFile(filepath.Join(dir, permissionsFile), data, 0600); err != nil {
		t.Fatal(err)
	}
	if LoadPermissions(dir).Shell {
		t.Fatal("malformed expiry admitted")
	}
	if _, err := LoadPermissionsStrict(dir); err == nil {
		t.Fatal("strict load accepted malformed expiry")
	}
	if err := RevertExpiredPermissions(dir, time.Now()); err == nil {
		t.Fatal("sweep accepted malformed expiry")
	}
	after, err := os.ReadFile(filepath.Join(dir, permissionsFile))
	if err != nil || !bytes.Equal(data, after) {
		t.Fatal("sweep replaced damaged policy")
	}
}

func TestPermissionLockKeepsOneInodeAcrossWriters(t *testing.T) {
	dir := t.TempDir()
	first, err := lockPermissions(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "permissions.guard.lock")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockPermissions(dir); !errors.Is(err, errPermissionLockBusy) {
		t.Fatalf("contending writer: got %v, want busy", err)
	}
	first.Release()
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("lock inode changed on release: %v", err)
	}
	second, err := lockPermissions(dir)
	if err != nil {
		t.Fatal(err)
	}
	second.Release()
}
