package catalog

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// errEnvFileRefused marks a module env file that writeEnvFile will not
// replace. The existing file is left exactly as it was.
var errEnvFileRefused = errors.New("refusing to replace module env file")

// renderEnvFile renders key=value pairs one per line, sorted by key, so the
// same values always produce the same bytes.
func renderEnvFile(values map[string]string) []byte {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(values[k])
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// writeEnvFile publishes a module env file, which may hold generated or
// operator supplied credentials, so that the new bytes are never readable
// through a broader mode than owner-only.
//
// os.WriteFile(path, data, 0600) applies the mode only when it creates the
// file: an existing 0644 file kept its mode and received the secrets. Instead
// the bytes go into a fresh temp file in the same directory (created 0600 by
// os.CreateTemp, and chmodded 0600 again before any byte is written), which is
// synced and then renamed over the destination. The old inode is never opened
// for writing, so a refusal or a failed write leaves the existing file and its
// secrets untouched.
//
// Policy for an existing destination (checked with Lstat, never followed):
//   - a symlink is refused, so a supplied link cannot redirect where secrets go;
//   - anything other than a regular file is refused;
//   - on Unix, a file with more than one hard link or owned by another uid is
//     refused (checkEnvFileOwnership), since replacing it would silently detach
//     a name someone else may rely on, or take over another user's file.
//
// Trust boundary: the services directory itself is trusted. A process that can
// write to that directory can race the Lstat and the rename; this writer does
// not defend against that, and it does not tighten the directory's own mode.
//
// Windows: 0600 only toggles the read-only attribute there; the new file's
// access comes from the ACL inherited from the services directory. This writer
// makes no claim about Windows ACLs.
//
// Content already exposed in an old broad-mode file is not remediated here:
// replacing the file stops further exposure of new bytes, but rotating a
// credential that was readable is a separate, operator-authorized step.
func writeEnvFile(path string, values map[string]string) error {
	if err := checkEnvFileDestination(path); err != nil {
		return err
	}
	data := renderEnvFile(values)

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp env file: %w", err)
	}
	tmpName := tmp.Name()
	published := false
	defer func() {
		if !published {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("restrict temp env file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp env file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp env file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp env file: %w", err)
	}

	// Recheck right before publication, in case the destination changed while
	// the temp file was written.
	if err := checkEnvFileDestination(path); err != nil {
		return err
	}
	if err := envFileRename(tmpName, path); err != nil {
		return fmt.Errorf("publish env file: %w", err)
	}
	published = true
	return nil
}

// envFileRename is the publication step; a test seam for a failed rename.
var envFileRename = os.Rename

// checkEnvFileDestination applies the replacement policy documented on
// writeEnvFile. A missing destination is allowed.
func checkEnvFileDestination(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect env file: %w", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w %s: it is a symlink", errEnvFileRefused, path)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w %s: not a regular file", errEnvFileRefused, path)
	}
	if err := checkEnvFileOwnership(fi); err != nil {
		return fmt.Errorf("%w %s: %v", errEnvFileRefused, path, err)
	}
	return nil
}
