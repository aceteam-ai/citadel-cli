package localmodels

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

type engineArchiveDownload func(context.Context, EngineAsset, io.Writer) error
type engineSmokeCheck func(context.Context, string, string) error

// InstallWindowsEngine installs a pinned engine only after an explicit CLI
// action. The root must be the caller's private per-user engine directory.
func InstallWindowsEngine(ctx context.Context, root, variant string, cachePaths ...string) (string, error) {
	if err := requireExplicitNetworkRequest(ctx); err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		return "", fmt.Errorf("the managed engine currently requires Windows x64")
	}
	assets, ok := WindowsEngineAssets()[variant]
	if !ok {
		return "", fmt.Errorf("unknown Windows engine variant %q", variant)
	}
	download := func(ctx context.Context, asset EngineAsset, output io.Writer) error {
		for _, source := range cachePaths {
			hit, err := copyCachedEngineArchive(ctx, source, asset, output)
			if err != nil {
				return err
			}
			if hit {
				return nil
			}
		}
		return downloadEngineArchive(ctx, pinnedEngineHTTPClient(releaseAssetHost), asset,
			asset.URL(), releaseAssetHost, output)
	}
	return installEngine(ctx, root, variant, assets, download, smokeWindowsEngine)
}

func installEngine(ctx context.Context, root, variant string, assets []EngineAsset,
	download engineArchiveDownload, smoke engineSmokeCheck) (string, error) {
	if len(assets) == 0 || variant == "" || strings.ContainsAny(variant, `/\:`) {
		return "", fmt.Errorf("invalid engine variant")
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("engine directory must be absolute")
	}
	if err := platform.EnsurePrivateDir(root); err != nil {
		return "", fmt.Errorf("secure engine directory: %w", err)
	}
	lock, err := worklock.AcquireFile(filepath.Join(root, ".install.lock"), EngineBuild, nil)
	if err != nil {
		return "", fmt.Errorf("acquire engine install lock: %w", err)
	}
	defer lock.Release()
	final := filepath.Join(root, EngineBuild+"-"+variant)
	if _, err := os.Lstat(final); err == nil {
		return "", fmt.Errorf("engine %s is already installed", variant)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect existing engine: %w", err)
	}
	stage, err := privateEngineStage(root)
	if err != nil {
		return "", fmt.Errorf("stage engine: %w", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(stage)
		}
	}()
	bin := filepath.Join(stage, "bin")
	if err := platform.EnsurePrivateDir(bin); err != nil {
		return "", fmt.Errorf("stage engine binaries: %w", err)
	}
	for _, asset := range assets {
		archive, err := os.CreateTemp(stage, ".download-")
		if err != nil {
			return "", fmt.Errorf("stage engine archive: %w", err)
		}
		archivePath := archive.Name()
		if err := platform.SecurePrivateFile(archivePath); err != nil {
			_ = archive.Close()
			_ = os.Remove(archivePath)
			return "", fmt.Errorf("secure engine archive: %w", err)
		}
		if err = download(ctx, asset, archive); err == nil {
			err = archive.Sync()
		}
		if err == nil {
			_, err = archive.Seek(0, io.SeekStart)
		}
		if err == nil {
			err = asset.Verify(archive)
		}
		if err == nil {
			_, err = archive.Seek(0, io.SeekStart)
		}
		if err == nil {
			info, statErr := archive.Stat()
			if statErr != nil {
				err = statErr
			} else {
				err = ExtractWindowsEngineZIP(archive, info.Size(), bin)
			}
		}
		closeErr := archive.Close()
		_ = os.Remove(archivePath)
		if err != nil {
			return "", fmt.Errorf("install %s: %w", asset.Name, err)
		}
		if closeErr != nil {
			return "", fmt.Errorf("close %s: %w", asset.Name, closeErr)
		}
	}
	server := filepath.Join(bin, "llama-server.exe")
	if _, err := os.Stat(server); err != nil {
		return "", fmt.Errorf("engine archive has no llama-server.exe: %w", err)
	}
	if err := smoke(ctx, server, variant); err != nil {
		return "", fmt.Errorf("engine smoke test refused install: %w", err)
	}
	if err := os.Rename(stage, final); err != nil {
		return "", fmt.Errorf("publish verified engine: %w", err)
	}
	published = true
	return filepath.Join(final, "bin", "llama-server.exe"), nil
}

// The private root makes choosing a fresh random child safe from another
// account. EnsurePrivateDir creates it with a protected ACL before any archive
// bytes are written, which MkdirTemp alone cannot guarantee on Windows.
func privateEngineStage(root string) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	stage := filepath.Join(root, ".stage-"+hex.EncodeToString(nonce[:]))
	if _, err := os.Lstat(stage); err == nil {
		return "", fmt.Errorf("engine staging directory already exists")
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := platform.EnsurePrivateDir(stage); err != nil {
		return "", err
	}
	return stage, nil
}

func smokeWindowsEngine(ctx context.Context, server, variant string) error {
	for _, check := range []struct {
		arg  string
		want string
	}{
		{arg: "--version", want: "12977"},
		{arg: "--list-devices", want: ""},
	} {
		probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		output, err := windowsEngineCommand(probeCtx, server, check.arg).CombinedOutput()
		cancel()
		if err != nil || check.want != "" && !strings.Contains(string(output), check.want) {
			return fmt.Errorf("%s failed: %v", check.arg, err)
		}
		if check.arg == "--list-devices" && strings.HasPrefix(variant, "cuda-") &&
			!strings.Contains(strings.ToLower(string(output)), "cuda") {
			return fmt.Errorf("CUDA device unavailable")
		}
		if check.arg == "--list-devices" && variant == "vulkan" &&
			!strings.Contains(strings.ToLower(string(output)), "vulkan") {
			return fmt.Errorf("Vulkan device unavailable")
		}
	}
	return nil
}
