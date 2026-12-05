package localmodels

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const (
	maxEngineZIPEntries = 4096
	maxEngineMemberSize = 1 << 30
	maxEngineTotalSize  = 2 << 30
)

// ExtractWindowsEngineZIP copies release binaries into an empty private staging
// directory. Callers must verify the complete archive against its compiled pin
// before calling this function, then smoke-test the staged engine before publish.
func ExtractWindowsEngineZIP(archive io.ReaderAt, size int64, stagingDir string) error {
	if size <= 0 {
		return fmt.Errorf("empty engine archive")
	}
	zr, err := zip.NewReader(archive, size)
	if err != nil {
		return fmt.Errorf("open engine archive: %w", err)
	}
	if len(zr.File) == 0 || len(zr.File) > maxEngineZIPEntries {
		return fmt.Errorf("invalid engine archive entry count")
	}
	root, err := os.OpenRoot(stagingDir)
	if err != nil {
		return fmt.Errorf("open engine staging directory: %w", err)
	}
	defer root.Close()
	seen := make(map[string]bool, len(zr.File))
	var total uint64
	for _, member := range zr.File {
		name, directory, err := engineMemberName(member)
		if err != nil {
			return err
		}
		if directory {
			continue
		}
		key := strings.ToLower(name)
		if seen[key] {
			return fmt.Errorf("duplicate engine archive member %q", name)
		}
		seen[key] = true
		if member.UncompressedSize64 > maxEngineMemberSize || total+member.UncompressedSize64 > maxEngineTotalSize {
			return fmt.Errorf("engine archive member %q exceeds size limit", name)
		}
		total += member.UncompressedSize64
	}
	if len(seen) == 0 {
		return fmt.Errorf("engine archive has no binaries")
	}
	for _, member := range zr.File {
		name, directory, _ := engineMemberName(member)
		if directory {
			continue
		}
		input, err := member.Open()
		if err != nil {
			return fmt.Errorf("open engine member %q: %w", name, err)
		}
		output, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			input.Close()
			return fmt.Errorf("create engine member %q: %w", name, err)
		}
		if err := platform.SecurePrivateFile(filepath.Join(stagingDir, name)); err != nil {
			_ = output.Close()
			_ = input.Close()
			return fmt.Errorf("secure engine member %q: %w", name, err)
		}
		written, copyErr := io.Copy(output, io.LimitReader(input, int64(member.UncompressedSize64)+1))
		if copyErr == nil && written == int64(member.UncompressedSize64) {
			copyErr = output.Sync()
		}
		closeErr := output.Close()
		inputErr := input.Close()
		if copyErr != nil || closeErr != nil || inputErr != nil || written != int64(member.UncompressedSize64) {
			return fmt.Errorf("copy engine member %q failed or changed size", name)
		}
	}
	return nil
}

func engineMemberName(member *zip.File) (string, bool, error) {
	name := member.Name
	if name == "" || strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "/") ||
		path.Clean(name) != strings.TrimSuffix(name, "/") || strings.Contains(name, "//") {
		return "", false, fmt.Errorf("unsafe engine archive member %q", name)
	}
	for _, component := range strings.Split(name, "/") {
		if component == ".." || component == "." || component == "" {
			return "", false, fmt.Errorf("unsafe engine archive member %q", name)
		}
	}
	if member.FileInfo().Mode()&os.ModeType != 0 && !member.FileInfo().IsDir() {
		return "", false, fmt.Errorf("non-regular engine archive member %q", name)
	}
	if member.FileInfo().IsDir() {
		return "", true, nil
	}
	for _, prefix := range []string{"build/bin/Release/", "build/bin/cudart/", "bin/Release/", "Release/", "cudart/"} {
		name = strings.TrimPrefix(name, prefix)
	}
	// The pinned CPU archive carries this license beside its binaries. It is
	// verified as part of the whole archive, but is not executable payload.
	if name == "LICENSE-LLVM-OpenMP" {
		return "", true, nil
	}
	if strings.Contains(name, "/") || name == "" ||
		!(strings.HasSuffix(strings.ToLower(name), ".exe") || strings.HasSuffix(strings.ToLower(name), ".dll")) {
		return "", false, fmt.Errorf("unexpected engine archive member %q", member.Name)
	}
	return name, false, nil
}
