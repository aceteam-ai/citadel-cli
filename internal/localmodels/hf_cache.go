package localmodels

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// copyFromCache looks up the pinned LFS object in each configured Hugging Face
// cache. A snapshot link is accepted only if it resolves inside that repo's
// cache tree. Every candidate is hashed before it can become a model file.
func (c *hfClient) copyFromCache(ctx context.Context, root, final, repo, commit string, file HFFile) (bool, error) {
	if file.SHA256 == "" {
		return false, nil
	}
	cacheName := "models--" + strings.ReplaceAll(repo, "/", "--")
	for _, source := range c.cachePaths {
		if !filepath.IsAbs(source) {
			continue
		}
		repoRoot := filepath.Join(source, cacheName)
		if filepath.Base(source) == cacheName {
			repoRoot = source
		}
		candidates := []string{
			filepath.Join(repoRoot, "snapshots", commit, filepath.FromSlash(file.Path)),
			filepath.Join(repoRoot, "blobs", file.SHA256),
		}
		for _, candidate := range candidates {
			resolved, ok := containedCacheFile(repoRoot, candidate, file.Size)
			if !ok {
				continue
			}
			if err := c.checkSpace(root, uint64(file.Size)); err != nil {
				return false, err
			}
			temp, err := os.CreateTemp(filepath.Dir(final), ".cache-")
			if err != nil {
				return false, err
			}
			name := temp.Name()
			if err := platform.SecurePrivateFile(name); err != nil {
				_ = temp.Close()
				_ = os.Remove(name)
				return false, err
			}
			input, err := os.Open(resolved)
			if err != nil {
				_ = temp.Close()
				_ = os.Remove(name)
				continue
			}
			copyErr := c.copyModel(ctx, root, temp, input, file.Size)
			_ = input.Close()
			if copyErr == nil {
				copyErr = temp.Sync()
			}
			closeErr := temp.Close()
			if copyErr == nil {
				copyErr = closeErr
			}
			if copyErr == nil {
				copyErr = verifyHFFile(name, file)
			}
			if copyErr != nil {
				_ = os.Remove(name)
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				continue
			}
			if err := os.Rename(name, final); err != nil {
				if !os.IsExist(err) {
					_ = os.Remove(name)
					return false, err
				}
				if err := os.Remove(final); err != nil {
					_ = os.Remove(name)
					return false, err
				}
				if err := os.Rename(name, final); err != nil {
					_ = os.Remove(name)
					return false, err
				}
			}
			return true, nil
		}
	}
	return false, nil
}

func containedCacheFile(repoRoot, candidate string, size int64) (string, bool) {
	base, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	relative, err := filepath.Rel(base, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return "", false
	}
	return resolved, true
}
