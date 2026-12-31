package localmodels

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

// The Basalt engine for NVIDIA Blackwell GPUs as a native Windows process
// (citadel-cli#2613). Upstream's archive holds the programs and the server's
// Python sources; cuBLAS and uv, which it leaves to the user, are pinned here
// too, so an install takes nothing from the machine's own CUDA or Python.

// BasaltBuild is the upstream release pinned in this Citadel build.
const BasaltBuild = "v0.11.0"

// basaltArchive is one pinned archive and where its members go.
type basaltArchive struct {
	EngineAsset
	Address string
	// Dest maps a member's slash path to its path in the install, "" to skip it.
	Dest func(member string) string
}

func basaltArchives() []basaltArchive {
	const cublas = "libcublas-windows-x86_64-13.1.0.3-archive"
	top := "basalt-" + BasaltBuild + "-windows-x64/"
	return []basaltArchive{
		{
			EngineAsset: EngineAsset{Name: "basalt-" + BasaltBuild + "-windows-x64.zip", Size: 106434979,
				SHA256: "9858b53058cb57808cb44b49049cc90360767dee3efe430eceeefa06fdb1db65"},
			Address: "https://github.com/jesdga95/basalt/releases/download/" + BasaltBuild + "/basalt-" + BasaltBuild + "-windows-x64.zip",
			Dest: func(member string) string {
				rel, ok := strings.CutPrefix(member, top)
				if !ok {
					return ""
				}
				return rel
			},
		},
		{
			// The cuBLAS of the CUDA 13.0.2 toolkit the release is built with.
			EngineAsset: EngineAsset{Name: cublas + ".zip", Size: 403672823,
				SHA256: "4ac4847bbe4f7709b244956fcfc32197a2954ee70b155cb67eebd9ee26f7e339"},
			Address: "https://developer.download.nvidia.com/compute/cuda/redist/libcublas/windows-x86_64/" + cublas + ".zip",
			Dest: func(member string) string {
				switch member {
				case cublas + "/bin/x64/cublas64_13.dll", cublas + "/bin/x64/cublasLt64_13.dll":
					return "bin/" + path.Base(member)
				case cublas + "/LICENSE":
					return "LICENSE-cuBLAS"
				}
				return ""
			},
		},
		{
			// The uv release upstream's own build pins.
			EngineAsset: EngineAsset{Name: "uv-x86_64-pc-windows-msvc.zip", Size: 17955780,
				SHA256: "6dbb02d79e419522f1c500f0adb1cddcff0cda7d59b0d66ea7f5e3b4a1b2f5f0"},
			Address: "https://github.com/astral-sh/uv/releases/download/0.12.19/uv-x86_64-pc-windows-msvc.zip",
			Dest: func(member string) string {
				if member == "uv.exe" {
					return "uv/uv.exe"
				}
				return ""
			},
		},
	}
}

func basaltAssetHost(address *url.URL) bool {
	return releaseAssetHost(address) || address != nil && address.Scheme == "https" && address.User == nil && address.Port() == "" && address.Fragment == "" &&
		address.Hostname() == "developer.download.nvidia.com"
}

// BasaltServerPath is the program of an install under root.
func BasaltServerPath(root string) string {
	return filepath.Join(root, BasaltBuild, "bin", "basalt.exe")
}

// basaltInstallSteps are the parts of an install that touch the network or run
// a program, separate so the rest is testable anywhere.
type basaltInstallSteps struct {
	download func(ctx context.Context, archive basaltArchive, output io.Writer) error
	// python makes the server's environment in dir; root outlives the staging.
	python func(ctx context.Context, root, dir string) error
	smoke  func(ctx context.Context, server string) error
}

// InstallWindowsBasalt installs the pinned engine under root, the caller's
// private per-user directory, only after an explicit CLI action.
func InstallWindowsBasalt(ctx context.Context, root string, output io.Writer, cachePaths ...string) (string, error) {
	if err := requireExplicitNetworkRequest(ctx); err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		return "", fmt.Errorf("the managed engine currently requires Windows x64")
	}
	return installBasalt(ctx, root, basaltArchives(), basaltInstallSteps{
		download: func(ctx context.Context, archive basaltArchive, w io.Writer) error {
			for _, source := range cachePaths {
				if hit, err := copyCachedEngineArchive(ctx, source, archive.EngineAsset, w); hit || err != nil {
					return err
				}
			}
			return downloadEngineArchive(ctx, pinnedEngineHTTPClient(basaltAssetHost), archive.EngineAsset,
				archive.Address, basaltAssetHost, w)
		},
		python: func(ctx context.Context, root, dir string) error {
			return runBasaltTool(basaltPythonCommand(ctx, root, dir), output)
		},
		// doctor fails unless the driver, a 12.x GPU, cuBLAS and the Python
		// packages are all usable.
		smoke: func(ctx context.Context, server string) error {
			return runBasaltTool(basaltCommand(ctx, server, "doctor"), output)
		},
	})
}

func installBasalt(ctx context.Context, root string, archives []basaltArchive, steps basaltInstallSteps) (string, error) {
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("engine directory must be absolute")
	}
	if err := platform.EnsurePrivateDir(root); err != nil {
		return "", fmt.Errorf("secure engine directory: %w", err)
	}
	lock, err := worklock.AcquireFile(filepath.Join(root, ".install.lock"), BasaltBuild, nil)
	if err != nil {
		return "", fmt.Errorf("acquire engine install lock: %w", err)
	}
	defer lock.Release()
	final := filepath.Join(root, BasaltBuild)
	if _, err := os.Lstat(final); err == nil {
		return "", fmt.Errorf("basalt %s is already installed", BasaltBuild)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect existing engine: %w", err)
	}
	stage, err := privateEngineStage(root)
	if err != nil {
		return "", fmt.Errorf("stage engine: %w", err)
	}
	// After the final rename there is nothing left at this path to remove.
	defer os.RemoveAll(stage)

	for _, archive := range archives {
		if err := stageBasaltArchive(ctx, stage, archive, steps.download); err != nil {
			return "", fmt.Errorf("install %s: %w", archive.Name, err)
		}
	}
	server := filepath.Join(stage, "bin", "basalt.exe")
	if info, err := os.Stat(server); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("engine archive has no basalt.exe")
	}
	if err := steps.python(ctx, root, stage); err != nil {
		return "", fmt.Errorf("create the engine's Python environment: %w", err)
	}
	if err := steps.smoke(ctx, server); err != nil {
		return "", fmt.Errorf("basalt doctor refused this machine: %w", err)
	}
	if err := os.Rename(stage, final); err != nil {
		return "", fmt.Errorf("publish verified engine: %w", err)
	}
	return BasaltServerPath(root), nil
}

func stageBasaltArchive(ctx context.Context, stage string, archive basaltArchive,
	download func(context.Context, basaltArchive, io.Writer) error) error {
	file, err := os.CreateTemp(stage, ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := platform.SecurePrivateFile(file.Name()); err != nil {
		return err
	}
	if err := download(ctx, archive, file); err != nil {
		return err
	}
	// Verify what was written, not only what was received.
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := archive.Verify(file); err != nil {
		return err
	}
	return extractBasaltZIP(file, archive.Size, stage, archive.Dest)
}

// extractBasaltZIP writes the members dest selects below dir, under the same
// size and entry bounds as the llama.cpp archives. A selected path that is not
// a plain relative path is refused, as is one that already exists.
func extractBasaltZIP(archive io.ReaderAt, size int64, dir string, dest func(string) string) error {
	zr, err := zip.NewReader(archive, size)
	if err != nil {
		return fmt.Errorf("open engine archive: %w", err)
	}
	if len(zr.File) > maxEngineZIPEntries {
		return fmt.Errorf("engine archive has too many entries")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var total uint64
	extracted := 0
	for _, member := range zr.File {
		name := dest(member.Name)
		if name == "" || strings.HasSuffix(member.Name, "/") {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) || strings.ContainsAny(name, "\\:\x00") || path.Clean(name) != name ||
			!member.Mode().IsRegular() {
			return fmt.Errorf("unsafe engine archive member %q", member.Name)
		}
		if member.UncompressedSize64 > maxEngineMemberSize || total+member.UncompressedSize64 > maxEngineTotalSize {
			return fmt.Errorf("engine archive member %q exceeds the size limit", member.Name)
		}
		total += member.UncompressedSize64
		if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
			return err
		}
		if err := extractBasaltMember(root, dir, member, name); err != nil {
			return fmt.Errorf("extract %q: %w", member.Name, err)
		}
		extracted++
	}
	if extracted == 0 {
		return fmt.Errorf("engine archive has none of the expected files")
	}
	return nil
}

func extractBasaltMember(root *os.Root, dir string, member *zip.File, name string) error {
	input, err := member.Open()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer output.Close()
	if err := platform.SecurePrivateFile(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
		return err
	}
	written, err := io.Copy(output, io.LimitReader(input, int64(member.UncompressedSize64)+1))
	if err != nil {
		return err
	}
	if written != int64(member.UncompressedSize64) {
		return fmt.Errorf("size changed")
	}
	return output.Close()
}

// basaltPythonCommand makes the server's environment from the archive's
// uv.lock, whose hashes pin every package. The interpreter is one uv downloads
// into root/python: outside the staging directory, because the environment
// refers to it by absolute path and the staging directory is renamed.
func basaltPythonCommand(ctx context.Context, root, dir string) *exec.Cmd {
	command := basaltCommand(ctx, filepath.Join(dir, "uv", "uv.exe"),
		"sync", "--locked", "--no-dev", "--managed-python", "--no-config", "--no-cache", "--project", dir)
	command.Env = append(command.Env, "UV_PYTHON_INSTALL_DIR="+filepath.Join(root, "python"))
	return command
}

// basaltCommand runs an installed program from its own directory, without the
// environment variables that would redirect its settings or its Python.
func basaltCommand(ctx context.Context, program string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, program, args...)
	command.Dir = filepath.Dir(program)
	command.Env = slices.DeleteFunc(os.Environ(), func(item string) bool {
		key, _, _ := strings.Cut(strings.ToUpper(item), "=")
		return key == "VIRTUAL_ENV" || strings.HasPrefix(key, "BASALT_") ||
			strings.HasPrefix(key, "PYTHON") || strings.HasPrefix(key, "UV_")
	})
	return command
}

func runBasaltTool(command *exec.Cmd, output io.Writer) error {
	command.Stdout = output
	command.Stderr = output
	return command.Run()
}

// BasaltRunArgs fixes the local server's network posture, like
// WindowsEngineRunArgs. /health answers 503 until the weights are loaded.
func BasaltRunArgs(model, keyFile string, port int) ([]string, error) {
	if model == "" || keyFile == "" || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid local engine launch settings")
	}
	return []string{
		"serve",
		"--model", model,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--api-key-file", keyFile,
		"--health-loading", "503",
		"--max-context", "32768",
	}, nil
}

// basaltReadyTimeout covers reading a pack of tens of gigabytes from disk.
const basaltReadyTimeout = 15 * time.Minute

// RunWindowsBasalt runs an installed engine in the foreground. The command's
// context owns its lifetime; ending basalt.exe ends the Python server it
// started, which upstream ties to it with a kill-on-close job.
func RunWindowsBasalt(ctx context.Context, server, model, keyFile string, port int,
	output io.Writer, ready func() error) error {
	args, err := BasaltRunArgs(model, keyFile, port)
	if err != nil {
		return err
	}
	return runEngineCommand(ctx, basaltCommand(ctx, server, args...), port, basaltReadyTimeout, output, ready)
}
