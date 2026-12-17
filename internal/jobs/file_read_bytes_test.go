package jobs

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fileReadBytesResult mirrors the JSON contract the coordinator decodes.
type fileReadBytesResult struct {
	Encoding  string `json:"encoding"`
	Content   string `json:"content"`
	Size      int    `json:"size"`
	Offset    *int64 `json:"offset"`
	TotalSize *int64 `json:"total_size"`
	EOF       *bool  `json:"eof"`
}

func runFileReadBytes(t *testing.T, ws string, payload map[string]string) fileReadBytesResult {
	t.Helper()
	h := NewFileReadBytesHandler(ws)
	out, err := h.Execute(JobContext{}, makeJob(payload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var result fileReadBytesResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	return result
}

// TestFileReadBytes_BinaryRoundTrip is the core proof that binary is no longer
// rejected: a file containing NUL bytes round-trips faithfully through base64.
func TestFileReadBytes_BinaryRoundTrip(t *testing.T) {
	ws := setupWorkspace(t)
	raw := []byte{0x89, 0x50, 0x4E, 0x47, 0x00, 0x0D, 0x0A, 0x00, 0xFF, 0x00}
	path := filepath.Join(ws, "binary.dat")
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	result := runFileReadBytes(t, ws, map[string]string{"path": path})

	if result.Encoding != "base64" {
		t.Errorf("encoding = %q, want \"base64\"", result.Encoding)
	}
	if result.Size != len(raw) {
		t.Errorf("size = %d, want %d", result.Size, len(raw))
	}
	decoded, err := base64.StdEncoding.DecodeString(result.Content)
	if err != nil {
		t.Fatalf("content is not valid standard base64: %v", err)
	}
	if !bytes.Equal(decoded, raw) {
		t.Errorf("decoded bytes %v != original %v", decoded, raw)
	}
}

func TestFileReadBytes_TextRoundTrip(t *testing.T) {
	ws := setupWorkspace(t)
	content := "line one\nline two\nline three\n"
	path := writeTestFile(t, ws, "test.txt", content)

	result := runFileReadBytes(t, ws, map[string]string{"path": path})

	decoded, err := base64.StdEncoding.DecodeString(result.Content)
	if err != nil {
		t.Fatalf("content is not valid standard base64: %v", err)
	}
	if string(decoded) != content {
		t.Errorf("decoded = %q, want %q", string(decoded), content)
	}
	// Crucially, no cat -n line numbering is applied.
	if strings.Contains(string(decoded), "\t") {
		t.Errorf("decoded content unexpectedly contains a tab (line numbering?): %q", string(decoded))
	}
}

func TestFileReadBytes_MaxBytesCap(t *testing.T) {
	ws := setupWorkspace(t)
	path := writeTestFile(t, ws, "big.bin", strings.Repeat("A", 100))

	h := NewFileReadBytesHandler(ws)
	_, err := h.Execute(JobContext{}, makeJob(map[string]string{
		"path":      path,
		"max_bytes": "10",
	}))
	if err == nil {
		t.Fatal("expected error when file exceeds max_bytes, got nil")
	}
	if !strings.Contains(err.Error(), "max_bytes") {
		t.Errorf("error should mention max_bytes, got: %v", err)
	}
}

func TestFileReadBytes_MaxBytesAllowsWithinCap(t *testing.T) {
	ws := setupWorkspace(t)
	raw := strings.Repeat("A", 100)
	path := writeTestFile(t, ws, "ok.bin", raw)

	result := runFileReadBytes(t, ws, map[string]string{
		"path":      path,
		"max_bytes": fmt.Sprintf("%d", len(raw)),
	})
	if result.Size != len(raw) {
		t.Errorf("size = %d, want %d", result.Size, len(raw))
	}
}

func TestFileReadBytes_HonorsLowerHardCap(t *testing.T) {
	ws := setupWorkspace(t)
	small := writeTestFile(t, ws, "small.bin", strings.Repeat("A", 8))
	h := NewFileReadBytesHandler(ws)
	h.MaxBytes = 8

	out, err := h.Execute(JobContext{}, makeJob(map[string]string{"path": small}))
	if err != nil {
		t.Fatalf("read within lower cap: %v", err)
	}
	var result fileReadBytesResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	if result.Size != 8 {
		t.Fatalf("size = %d, want 8", result.Size)
	}

	big := writeTestFile(t, ws, "big.bin", strings.Repeat("A", 9))
	if _, err := h.Execute(JobContext{}, makeJob(map[string]string{"path": big})); err == nil {
		t.Fatal("file above lower hard cap was accepted")
	}
	if _, err := h.Execute(JobContext{}, makeJob(map[string]string{
		"path": big, "max_bytes": "9",
	})); err == nil {
		t.Fatal("payload max_bytes raised the lower hard cap")
	}
}

func TestFileReadBytes_RangeRoundTrip(t *testing.T) {
	ws := setupWorkspace(t)
	raw := []byte("0123456789abcdef")
	path := filepath.Join(ws, "range.bin")
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	result := runFileReadBytes(t, ws, map[string]string{
		"path": path, "offset": "4", "length": "6",
	})
	decoded, err := base64.StdEncoding.DecodeString(result.Content)
	if err != nil {
		t.Fatalf("content is not valid standard base64: %v", err)
	}
	if string(decoded) != "456789" {
		t.Fatalf("decoded = %q, want %q", decoded, "456789")
	}
	if result.Offset == nil || *result.Offset != 4 {
		t.Fatalf("offset = %v, want 4", result.Offset)
	}
	if result.TotalSize == nil || *result.TotalSize != int64(len(raw)) {
		t.Fatalf("total_size = %v, want %d", result.TotalSize, len(raw))
	}
	if result.EOF == nil || *result.EOF {
		t.Fatalf("eof = %v, want false", result.EOF)
	}
}

func TestFileReadBytes_RangeClampsAtEOF(t *testing.T) {
	ws := setupWorkspace(t)
	path := writeTestFile(t, ws, "range.txt", "0123456789")

	result := runFileReadBytes(t, ws, map[string]string{
		"path": path, "offset": "8", "length": "8",
	})
	decoded, err := base64.StdEncoding.DecodeString(result.Content)
	if err != nil {
		t.Fatalf("content is not valid standard base64: %v", err)
	}
	if string(decoded) != "89" {
		t.Fatalf("decoded = %q, want %q", decoded, "89")
	}
	if result.Size != 2 || result.EOF == nil || !*result.EOF {
		t.Fatalf("size/eof = %d/%v, want 2/true", result.Size, result.EOF)
	}
}

func TestFileReadBytes_RangeAtEOFIsEmpty(t *testing.T) {
	ws := setupWorkspace(t)
	path := writeTestFile(t, ws, "range.txt", "0123456789")

	result := runFileReadBytes(t, ws, map[string]string{
		"path": path, "offset": "10", "length": "8",
	})
	if result.Size != 0 || result.Content != "" || result.EOF == nil || !*result.EOF {
		t.Fatalf("result = %+v, want empty EOF chunk", result)
	}
}

func TestFileReadBytes_RangeValidation(t *testing.T) {
	ws := setupWorkspace(t)
	path := writeTestFile(t, ws, "range.txt", "0123456789")
	h := NewFileReadBytesHandler(ws)
	tests := []map[string]string{
		{"path": path, "offset": "0"},
		{"path": path, "length": "1"},
		{"path": path, "offset": "-1", "length": "1"},
		{"path": path, "offset": "nope", "length": "1"},
		{"path": path, "offset": "0", "length": "0"},
		{"path": path, "offset": "0", "length": fmt.Sprintf("%d", maxReadChunkBytes+1)},
		{"path": path, "offset": "11", "length": "1"},
	}
	for _, payload := range tests {
		if _, err := h.Execute(JobContext{}, makeJob(payload)); err == nil {
			t.Errorf("payload %v: expected error", payload)
		}
	}
}

func TestFileReadBytes_WholeFileResponseStaysBackwardCompatible(t *testing.T) {
	ws := setupWorkspace(t)
	path := writeTestFile(t, ws, "legacy.txt", "legacy")

	result := runFileReadBytes(t, ws, map[string]string{"path": path})
	if result.Offset != nil || result.TotalSize != nil || result.EOF != nil {
		t.Fatalf("legacy response gained range fields: %+v", result)
	}
}

func TestFileReadBytes_InvalidMaxBytes(t *testing.T) {
	ws := setupWorkspace(t)
	path := writeTestFile(t, ws, "f.txt", "hi")

	h := NewFileReadBytesHandler(ws)
	_, err := h.Execute(JobContext{}, makeJob(map[string]string{
		"path":      path,
		"max_bytes": "not-a-number",
	}))
	if err == nil {
		t.Fatal("expected error for invalid max_bytes, got nil")
	}
}

func TestFileReadBytes_PathTraversal(t *testing.T) {
	ws := setupWorkspace(t)
	h := NewFileReadBytesHandler(ws)
	_, err := h.Execute(JobContext{}, makeJob(map[string]string{
		"path": "/etc/passwd",
	}))
	if err == nil {
		t.Fatal("expected error for path outside workspace, got nil")
	}
	if !strings.Contains(err.Error(), "path validation") {
		t.Errorf("error should mention path validation, got: %v", err)
	}
}

func TestFileReadBytes_RejectsDirectory(t *testing.T) {
	ws := setupWorkspace(t)
	sub := filepath.Join(ws, "subdir")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	h := NewFileReadBytesHandler(ws)
	_, err := h.Execute(JobContext{}, makeJob(map[string]string{"path": sub}))
	if err == nil {
		t.Fatal("expected error when reading a directory, got nil")
	}
	if !strings.Contains(err.Error(), "directory") {
		t.Errorf("error should mention directory, got: %v", err)
	}
}

func TestFileReadBytes_MissingPath(t *testing.T) {
	ws := setupWorkspace(t)
	h := NewFileReadBytesHandler(ws)
	_, err := h.Execute(JobContext{}, makeJob(map[string]string{}))
	if err == nil {
		t.Fatal("expected error for missing path, got nil")
	}
}

func TestFileReadBytes_NonExistent(t *testing.T) {
	ws := setupWorkspace(t)
	h := NewFileReadBytesHandler(ws)
	_, err := h.Execute(JobContext{}, makeJob(map[string]string{
		"path": filepath.Join(ws, "nope.dat"),
	}))
	if err == nil {
		t.Fatal("expected error for non-existent file, got nil")
	}
}

// TestFileReadBytes_SymlinkSwapAfterValidationRefused swaps a validated
// workspace entry (the file itself, or an ancestor directory) for a symlink
// that points outside the workspace between validation and open. The rooted
// open must refuse it and never return the outside bytes.
func TestFileReadBytes_SymlinkSwapAfterValidationRefused(t *testing.T) {
	const secret = "OUTSIDE-SECRET"
	for _, tc := range []struct {
		name    string
		request string // workspace-relative path that is validated
		swap    string // workspace-relative entry replaced by a symlink
		target  string // outside entry the symlink points at
	}{
		{name: "final component", request: "doc.bin", swap: "doc.bin", target: "secret.bin"},
		{name: "ancestor directory", request: "dir/doc.bin", swap: "dir", target: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := setupWorkspace(t)
			outside := setupWorkspace(t)
			writeTestFile(t, outside, "secret.bin", secret)
			writeTestFile(t, outside, "doc.bin", secret)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(ws, tc.request)), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, ws, tc.request, "inside")

			h := NewFileReadBytesHandler(ws)
			swapped := false
			h.beforeOpen = func(string) {
				entry := filepath.Join(ws, tc.swap)
				if err := os.RemoveAll(entry); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(outside, tc.target), entry); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				swapped = true
			}
			out, err := h.Execute(JobContext{}, makeJob(map[string]string{"path": filepath.Join(ws, tc.request)}))
			if !swapped {
				t.Fatal("swap hook did not run between validation and open")
			}
			if err == nil {
				t.Fatalf("symlink swapped after validation was read: %s", out)
			}
			if strings.Contains(string(out), base64.StdEncoding.EncodeToString([]byte(secret))) {
				t.Fatal("outside bytes returned")
			}
		})
	}
}

func TestFileReadBytes_SizeLimitErrorNamesBound(t *testing.T) {
	ws := setupWorkspace(t)
	big := writeTestFile(t, ws, "big.bin", strings.Repeat("A", 9))
	h := NewFileReadBytesHandler(ws)
	h.MaxBytes = 8
	_, err := h.Execute(JobContext{}, makeJob(map[string]string{"path": big}))
	if err == nil || !strings.Contains(err.Error(), "file size 9 exceeds max_bytes 8") {
		t.Fatalf("err = %v, want the size bound error", err)
	}
}
