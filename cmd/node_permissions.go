package cmd

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/network"
)

func startPermissionExpiryMonitor(parent context.Context, dir string) func() {
	if err := config.RevertExpiredPermissions(dir, time.Now()); err != nil {
		log.Printf("[permission] startup expiry sweep failed: %v", err)
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		config.WatchPermissionExpiries(ctx, dir)
	}()
	return func() { cancel(); <-done }
}

// nodePermissionsDir is the machine-convergent store for the permission policy
// enforced by a Citadel worker. platform.ConfigDir is invoker-scoped, so a
// system service and an interactive control center can otherwise read and write
// different permissions.yaml files for the same enrolled node.
func nodePermissionsDir() string {
	return network.GetNodeConfigDir()
}

func loadNodePermissions() *config.Permissions {
	return config.LoadPermissions(nodePermissionsDir())
}

func loadNodePermissionsStrict() (*config.Permissions, error) {
	return config.LoadPermissionsStrict(nodePermissionsDir())
}

// saveNodePermissions writes p as the whole policy. It refuses when the file
// on disk cannot be parsed: p was then loaded as the defaults, and saving it
// would silently drop every setting the file holds (including co-browse
// public-only).
func saveNodePermissions(p *config.Permissions) error {
	return savePermissionsChecked(nodePermissionsDir(), p)
}

// savePermissionsChecked also keeps, from the file as it is now, every field
// the Control Center never edits, so a struct loaded earlier cannot turn them
// back. CobrowsePublicOnly is such a field: only APPLY_DEVICE_CONFIG (on only)
// and 'citadel permission cobrowse-public-only' change it. SetupPosture is
// another: the setup page writes it and only 'citadel permission
// setup-posture disable' clears it (citadel-cli#1867 C5), so a struct loaded
// before a setup-page connect cannot drop it.
func savePermissionsChecked(dir string, p *config.Permissions) error {
	cur, err := config.LoadPermissionsStrict(dir)
	if err != nil {
		return fmt.Errorf("the node permissions file must be readable before it can be changed: %w", err)
	}
	next := *p
	next.CobrowsePublicOnly = cur.CobrowsePublicOnly
	next.SetupPosture = cur.SetupPosture
	// The existing whole-policy UI does not edit the local harness setting.
	// A stale snapshot must not enable it or undo a later local disable.
	next.Harness = cur.Harness
	// Likewise for Streams: only `citadel permission streams` changes it.
	next.Streams = cur.Streams
	// And for ComputerUse: only `citadel permission computer-use` changes it.
	next.ComputerUse = cur.ComputerUse
	// And for WorkspaceUncappedDisk: only its own local command changes it.
	next.WorkspaceUncappedDisk = cur.WorkspaceUncappedDisk
	next.Browser = cur.Browser
	next.ContainerHost = cur.ContainerHost
	next.ExpiresAt = cur.ExpiresAt
	return config.SavePermissions(dir, &next)
}

// toggleNodePermission sets one Built-in Services toggle against the file as
// it is now: a strict load, one field, a save. Nothing else is written back,
// so the co-browse public-only guard and the setup posture marker stay.
func toggleNodePermission(dir, name string, enabled bool) error {
	_, err := config.UpdatePermissions(dir, func(p *config.Permissions) error {
		switch name {
		case "Console", "Desktop", "Files", "Shell", "Browser":
			return p.SetSurface(strings.ToLower(name), enabled, nil)
		case "Services":
			p.Services = enabled
		case "SSH":
			p.SSH = enabled
		case "Provision":
			p.Provision = enabled
		default:
			return fmt.Errorf("unknown permission %q", name)
		}
		return nil
	})
	return err
}
