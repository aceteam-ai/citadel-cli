package config

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"time"
)

func (p *Permissions) expiringSurfaces() map[string]*bool {
	return map[string]*bool{
		"browser": &p.Browser, "desktop": &p.Desktop, "files": &p.Files,
		"console": &p.Console, "shell": &p.Shell, "container_host": &p.ContainerHost,
	}
}

// SetSurface replaces an explicit grant, including its deadline. A disable
// always clears the deadline. A nil deadline enables permanently.
func (p *Permissions) SetSurface(surface string, enabled bool, expiresAt *time.Time) error {
	flag, ok := p.expiringSurfaces()[surface]
	if !ok {
		return fmt.Errorf("unknown permission surface %q", surface)
	}
	if enabled && expiresAt != nil && expiresAt.IsZero() {
		return fmt.Errorf("expiresAt must be a nonzero RFC 3339 timestamp")
	}
	linkedDeadline := false
	if surface == "desktop" && p.BrowserInherited {
		browserDeadline, hasBrowserDeadline := p.ExpiresAt["browser"]
		desktopDeadline, hasDesktopDeadline := p.ExpiresAt["desktop"]
		linkedDeadline = !hasBrowserDeadline || (hasDesktopDeadline && browserDeadline.Equal(desktopDeadline))
	}
	*flag = enabled
	delete(p.ExpiresAt, surface)
	if enabled && expiresAt != nil {
		if p.ExpiresAt == nil {
			p.ExpiresAt = make(map[string]time.Time)
		}
		p.ExpiresAt[surface] = expiresAt.UTC()
	}
	if surface == "browser" {
		p.BrowserInherited = false
	} else if surface == "desktop" {
		if p.BrowserInherited {
			if linkedDeadline {
				delete(p.ExpiresAt, "browser")
			}
		}
		p.syncInheritedBrowser()
	}
	return nil
}

// applyExpiries masks expired flags without losing the deadline. The worker
// sweep still needs that metadata to persist and audit the transition.
func (p *Permissions) applyExpiries(now time.Time) {
	for surface, flag := range p.expiringSurfaces() {
		if deadline, ok := p.ExpiresAt[surface]; ok && !now.Before(deadline) {
			*flag = false
		}
	}
	p.syncInheritedBrowser()
}

var errPermissionLockBusy = errors.New("permission lock busy")

func lockPermissions(dir string) (*permissionLock, error) {
	// A stable lock inode serializes every writer, including an expiry sweep
	// racing a CLI renewal. The lock is never removed on release.
	path := filepath.Join(dir, "permissions.guard.lock")
	owner := filepath.Join(dir, permissionsFile)
	for attempts := 0; attempts <= 25; attempts++ {
		lock, err := acquirePermissionLock(path, owner)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, errPermissionLockBusy) {
			return nil, err
		}
		if attempts == 25 {
			return nil, fmt.Errorf("permission store busy; retry the change: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	panic("unreachable")
}

// UpdatePermissions serializes a strict read-modify-write with the worker's
// expiry sweep and other saves, including commands in another process.
func UpdatePermissions(dir string, update func(*Permissions) error) (*Permissions, error) {
	lock, err := lockPermissions(dir)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	p, err := LoadPermissionsStrict(dir)
	if err != nil {
		return nil, err
	}
	if err := update(p); err != nil {
		return nil, err
	}
	if err := savePermissions(dir, p); err != nil {
		return nil, err
	}
	return p, nil
}

// RevertExpiredPermissions persists all due revocations using the node's
// wall clock. Run before startup snapshots as well as periodically.
func RevertExpiredPermissions(dir string, now time.Time) error {
	lock, err := lockPermissions(dir)
	if err != nil {
		return err
	}
	defer lock.Release()
	p, err := loadPermissionsRaw(dir)
	if err != nil {
		return err
	}
	var expired []string
	browserWasEnabled := p.Browser
	browserExpired := false
	for surface, flag := range p.expiringSurfaces() {
		if deadline, ok := p.ExpiresAt[surface]; ok && !now.Before(deadline) {
			*flag = false
			delete(p.ExpiresAt, surface)
			expired = append(expired, surface)
			if surface == "browser" {
				browserExpired = true
			}
		}
	}
	p.syncInheritedBrowser()
	if browserWasEnabled && !p.Browser && !browserExpired {
		delete(p.ExpiresAt, "browser")
		expired = append(expired, "browser")
	}
	if len(expired) == 0 {
		return nil
	}
	if err := savePermissions(dir, p); err != nil {
		return err
	}
	sort.Strings(expired)
	for _, surface := range expired {
		log.Printf("[permission] audit %s=off actor=expiry", surface)
	}
	return nil
}

// WatchPermissionExpiries keeps the file consistent with live gate decisions.
// Gates enforce exact deadlines even between ticks or if a rewrite fails.
func WatchPermissionExpiries(ctx context.Context, dir string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := RevertExpiredPermissions(dir, time.Now()); err != nil {
				log.Printf("[permission] expiry sweep failed: %v", err)
			}
		}
	}
}
