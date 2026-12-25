//go:build !linux && !windows

package cmd

import "github.com/aceteam-ai/citadel-cli/internal/cirunner"

func ciProvisionState() cirunner.ProvisionState {
	return cirunner.ProvisionState{Status: cirunner.ProvisionUnsupported, Detail: "the CI runner role is only supported on Linux"}
}

func serveCIRunner(ciServeOptions) error         { return cirunner.ErrUnsupportedPlatform }
func applyCIFirewall(string) error               { return cirunner.ErrUnsupportedPlatform }
func provisionCIRunner(ciProvisionOptions) error { return cirunner.ErrUnsupportedPlatform }
func unprovisionCIRunner() error                 { return cirunner.ErrUnsupportedPlatform }
