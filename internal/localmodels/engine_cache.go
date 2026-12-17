package localmodels

import (
	"context"
	"io"
	"os"
	"path/filepath"
)

// Engine archives in a configured cache are named by the compiled SHA256 pin.
// An invalid or absent cache candidate falls through to the next source.
func copyCachedEngineArchive(ctx context.Context, source string, asset EngineAsset, output io.Writer) (bool, error) {
	if !filepath.IsAbs(source) {
		return false, nil
	}
	for _, name := range []string{asset.SHA256, asset.SHA256 + ".zip"} {
		candidate := filepath.Join(source, "engines", name)
		info, err := os.Lstat(candidate)
		if err != nil || !info.Mode().IsRegular() || info.Size() != asset.Size {
			continue
		}
		file, err := os.Open(candidate)
		if err != nil {
			continue
		}
		if err := asset.Verify(&contextReader{ctx: ctx, reader: file}); err != nil {
			_ = file.Close()
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			continue
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			_ = file.Close()
			continue
		}
		_, copyErr := io.Copy(output, &contextReader{ctx: ctx, reader: file})
		closeErr := file.Close()
		if copyErr != nil {
			return false, copyErr
		}
		if closeErr != nil {
			return false, closeErr
		}
		return true, nil
	}
	return false, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
