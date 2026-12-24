//go:build linux || darwin

package housekeeping

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

// The native prunes trust the directory they are given. `uv cache prune`
// removes every top-level entry it does not recognize, and `pnpm store prune`
// removes any unlinked file below <version>/files whatever its directory is
// called. A policy root one level too high would therefore lose unrelated data,
// so a root must look like a store of the declared kind and hold nothing else.
const cachedirTagSignature = "Signature: 8a477f597d28d172789f06886806bc55"

var (
	uvBucket = regexp.MustCompile(`^(wheels|built-wheels|sdists|flat-index|git|interpreter|simple|archive|builds|environments|python|binaries)-v[0-9]+$`)
	// uvTemporary is the name an interrupted uv leaves for a temporary directory.
	uvTemporary = regexp.MustCompile(`^\.tmp[A-Za-z0-9]{6}$`)

	pnpmVersionDir = regexp.MustCompile(`^v[0-9]+$`)
	pnpmStoreDir   = regexp.MustCompile(`^(files|index|links|projects|tmp|\.tmp)$`)
	pnpmStoreFile  = regexp.MustCompile(`^(index\.db(-wal|-shm|-journal)?|\.pnpm-needs-build-marker)$`)
	// pnpmHosted is a package pnpm stores under its escaped tarball location.
	pnpmHosted = regexp.MustCompile(`^[A-Za-z0-9.@_-]+\+[^/]*$`)
	pnpmShard  = regexp.MustCompile(`^[0-9a-f]{2}$`)
)

// looksLikeStore requires positive evidence that root is a store of kind. An
// entry it does not know, a symlink or a read error answers false.
func looksLikeStore(kind, root string) bool {
	switch kind {
	case "uv_cache":
		return looksLikeUVCache(root)
	case "pnpm_store":
		return looksLikePnpmStore(root)
	}
	return false
}

// onlyKnownEntries reports whether every entry of dir is accepted, and how many
// there are.
func onlyKnownEntries(dir string, known func(fs.DirEntry) bool) (int, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, false
	}
	for _, entry := range entries {
		if !known(entry) {
			return 0, false
		}
	}
	return len(entries), true
}

func looksLikeUVCache(root string) bool {
	tagged := false
	_, ok := onlyKnownEntries(root, func(entry fs.DirEntry) bool {
		switch entry.Name() {
		case "CACHEDIR.TAG":
			tagged = entry.Type().IsRegular() && hasCachedirSignature(filepath.Join(root, entry.Name()))
			return tagged
		case ".gitignore", ".lock":
			return entry.Type().IsRegular()
		}
		return entry.IsDir() && (uvBucket.MatchString(entry.Name()) || uvTemporary.MatchString(entry.Name()))
	})
	return ok && tagged
}

func hasCachedirSignature(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	head := make([]byte, len(cachedirTagSignature))
	_, err = io.ReadFull(file, head)
	return err == nil && string(head) == cachedirTagSignature
}

// looksLikePnpmStore accepts a version directory (v10) or a parent holding only
// version directories: pnpm appends its own version to a root that lacks it.
func looksLikePnpmStore(root string) bool {
	if pnpmVersionDir.MatchString(filepath.Base(root)) {
		return looksLikePnpmVersion(root)
	}
	count, ok := onlyKnownEntries(root, func(entry fs.DirEntry) bool {
		return entry.IsDir() && pnpmVersionDir.MatchString(entry.Name()) && looksLikePnpmVersion(filepath.Join(root, entry.Name()))
	})
	return ok && count != 0
}

func looksLikePnpmVersion(dir string) bool {
	hasFiles := false
	_, ok := onlyKnownEntries(dir, func(entry fs.DirEntry) bool {
		name := entry.Name()
		if name == "files" {
			hasFiles = entry.IsDir()
		}
		if entry.IsDir() {
			return pnpmStoreDir.MatchString(name) || pnpmHosted.MatchString(name)
		}
		return entry.Type().IsRegular() && pnpmStoreFile.MatchString(name)
	})
	if !ok || !hasFiles {
		return false
	}
	_, ok = onlyKnownEntries(filepath.Join(dir, "files"), func(entry fs.DirEntry) bool {
		return entry.IsDir() && pnpmShard.MatchString(entry.Name())
	})
	return ok
}
