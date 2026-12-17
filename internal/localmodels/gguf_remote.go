package localmodels

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func parseGGUFContentRange(value string, fileSize int64) (int64, error) {
	if !strings.HasPrefix(value, "bytes 0-") {
		return 0, fmt.Errorf("GGUF header range did not start at zero")
	}
	endText, totalText, ok := strings.Cut(strings.TrimPrefix(value, "bytes 0-"), "/")
	if !ok || totalText != strconv.FormatInt(fileSize, 10) {
		return 0, fmt.Errorf("GGUF header range size differs from manifest")
	}
	end, err := strconv.ParseInt(endText, 10, 64)
	if err != nil || end < 0 || end >= fileSize || end >= GGUFHeaderLimit {
		return 0, fmt.Errorf("GGUF header range exceeds limit")
	}
	return end + 1, nil
}

// readGGUFHeader requests only a bounded prefix from the pinned repository
// commit. The same host and redirect allowlist as a model download applies.
func (c *hfClient) readGGUFHeader(ctx context.Context, repo, commit string, file HFFile) (GGUFHeader, error) {
	if err := validateHFFile(file); err != nil {
		return GGUFHeader{}, err
	}
	address := hfResolveURL(c.base, repo, commit, file.Path)
	parsed, err := url.Parse(address)
	if err != nil || !c.allowedURL(parsed) {
		return GGUFHeader{}, fmt.Errorf("GGUF header URL refused")
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, address, nil)
	if err != nil {
		return GGUFHeader{}, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", GGUFHeaderLimit-1))
	if c.token != "" && parsed.Hostname() == c.base.Hostname() {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return GGUFHeader{}, err
	}
	defer resp.Body.Close()
	var expected int64
	switch resp.StatusCode {
	case http.StatusPartialContent:
		expected, err = parseGGUFContentRange(resp.Header.Get("Content-Range"), file.Size)
		if err != nil {
			return GGUFHeader{}, err
		}
	case http.StatusOK:
		if resp.ContentLength != file.Size {
			return GGUFHeader{}, fmt.Errorf("unbounded GGUF header response refused")
		}
		expected = min(file.Size, GGUFHeaderLimit)
	default:
		return GGUFHeader{}, fmt.Errorf("GGUF header returned HTTP %d", resp.StatusCode)
	}
	prefix, err := io.ReadAll(io.LimitReader(resp.Body, GGUFHeaderLimit+1))
	if err != nil || int64(len(prefix)) != expected {
		return GGUFHeader{}, fmt.Errorf("truncated or oversized GGUF header response")
	}
	header, err := ParseGGUFHeader(prefix, uint64(file.Size))
	if err != nil {
		return GGUFHeader{}, err
	}
	header.Path = file.Path
	return header, nil
}
