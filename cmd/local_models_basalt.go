package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	svcports "github.com/aceteam-ai/citadel-cli/services"
	"github.com/spf13/cobra"
)

// basaltVariant names the Basalt engine in `citadel local models` (#2613). It
// is never chosen by "auto": it runs a different model format.
const basaltVariant = "basalt"

// localBasaltRoot returns the private directory the engine is installed under,
// after refusing a machine that cannot run it.
func localBasaltRoot() (string, error) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		return "", fmt.Errorf("the native basalt engine currently requires Windows x64")
	}
	if reason := svcports.ComputeCapStartRefusal("basalt", gpuComputeCapsFn); reason != "" {
		return "", fmt.Errorf("cannot use %s", reason)
	}
	root := filepath.Join(platform.ConfigDir(), "engines", "basalt")
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("local engine config directory must be absolute")
	}
	return root, prepareLocalEngineParent(root)
}

func installLocalBasalt(cmd *cobra.Command) error {
	root, err := localBasaltRoot()
	if err != nil {
		return err
	}
	cachePaths, err := localmodels.LoadCacheSources(localModelsCacheSettingsPath())
	if err != nil {
		return err
	}
	server, err := localmodels.InstallWindowsBasalt(localmodels.WithExplicitNetworkRequest(cmd.Context()), root, cmd.ErrOrStderr(), cachePaths...)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Verified local engine installed: %s\n", server)
	return err
}

func runLocalBasalt(cmd *cobra.Command, model string) error {
	if localModelsVariant != "auto" && localModelsVariant != basaltVariant {
		return fmt.Errorf("a .basalt pack runs on the basalt engine, not on %q", localModelsVariant)
	}
	if localModelsAlias != "" {
		return fmt.Errorf("--alias applies to GGUF files only, not to the basalt engine")
	}
	root, err := localBasaltRoot()
	if err != nil {
		return err
	}
	if err := platform.ValidatePrivateDir(root); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("verify private engine directory: %w", err)
	}
	server := localmodels.BasaltServerPath(root)
	if info, err := os.Stat(server); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("the basalt engine is not installed; run citadel local models engine install --variant basalt")
	}
	return runLocalEngine(cmd, "", func(ctx context.Context, keyPath string, port int, ready func() error) error {
		return localmodels.RunWindowsBasalt(ctx, server, model, keyPath, port, cmd.ErrOrStderr(), ready)
	})
}
