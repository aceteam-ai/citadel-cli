//go:build linux

package jobs

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

type chunkReply struct {
	Path       string `json:"path"`
	NextOffset int64  `json:"next_offset"`
	Complete   bool   `json:"complete"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}

func chunkFixture(t *testing.T) *FileWriteChunkHandler {
	t.Helper()
	h := NewFileWriteChunkHandler(t.TempDir())
	if !h.Configured() {
		t.Skip("create-only staging unavailable")
	}
	h.freeBytes = func(string) (uint64, error) { return 1 << 50, nil }
	return h
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func chunkJob(id, dest string, total, offset int64, data []byte, sum string) *nexus.Job {
	return &nexus.Job{Type: "FILE_WRITE_CHUNK", Payload: map[string]string{
		"upload_id": id, "dest_path": dest, "expected_sha256": sum,
		"total_size": strconv.FormatInt(total, 10), "offset": strconv.FormatInt(offset, 10),
		"content": base64.StdEncoding.EncodeToString(data),
	}}
}

func mustChunk(t *testing.T, h *FileWriteChunkHandler, job *nexus.Job) chunkReply {
	t.Helper()
	raw, err := h.Execute(JobContext{}, job)
	if err != nil {
		t.Fatal(err)
	}
	var r chunkReply
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func refuseChunk(t *testing.T, h *FileWriteChunkHandler, job *nexus.Job, reason string) error {
	t.Helper()
	out, err := h.Execute(JobContext{}, job)
	got, terminal := TerminalTransferRefusal(err)
	if out != nil || got != reason || !terminal {
		t.Fatalf("got %q, %v (terminal %v), want terminal %s", out, err, terminal, reason)
	}
	return err
}

func stagedUploads(t *testing.T, h *FileWriteChunkHandler) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(h.WorkspaceDir, fileWriteChunkDir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestFileWriteChunkAssemblesAndPublishesOnce(t *testing.T) {
	h := chunkFixture(t)
	body := bytes.Repeat([]byte("synthetic-"), 30000)
	total, dest := int64(len(body)), "archive/a/original.bin"
	path := filepath.Join(h.WorkspaceDir, filepath.FromSlash(dest))
	const size = 100000
	for off := 0; off < len(body); off += size {
		end := min(off+size, len(body))
		sum := ""
		if end == len(body) {
			sum = hexSum(body)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("destination visible before completion: %v", err)
		}
		r := mustChunk(t, h, chunkJob("up1", dest, total, int64(off), body[off:end], sum))
		if r.NextOffset != int64(end) || r.Complete != (end == len(body)) || r.Path != dest {
			t.Fatalf("reply at %d = %+v", off, r)
		}
		if r.Complete && (r.SHA256 != hexSum(body) || r.Size != total) {
			t.Fatalf("receipt = %+v", r)
		}
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("published bytes differ: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %v", info.Mode())
	}
	if left := stagedUploads(t, h); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}

	// A lost final reply, then a full resend under a new id, both succeed.
	last := total - total%size
	if last == total {
		last -= size
	}
	if r := mustChunk(t, h, chunkJob("up1", dest, total, last, body[last:], hexSum(body))); !r.Complete {
		t.Fatalf("final resend = %+v", r)
	}
	if r := mustChunk(t, h, chunkJob("up2", dest, total, 0, body[:size], hexSum(body))); !r.Complete {
		t.Fatalf("early completion = %+v", r)
	}
	// Without the digest up front, the write-once decision comes at the end.
	mustChunk(t, h, chunkJob("up3", dest, total, 0, body[:size], ""))
	for off := int64(size); off < total; off += size {
		end := min(off+size, total)
		sum := ""
		if end == total {
			sum = hexSum(body)
		}
		mustChunk(t, h, chunkJob("up3", dest, total, off, body[off:end], sum))
	}
	other := bytes.Repeat([]byte("x"), 10)
	refuseChunk(t, h, chunkJob("up4", dest, 10, 0, other, hexSum(other)), "destination_exists")
	if got, _ := os.ReadFile(path); !bytes.Equal(got, body) {
		t.Fatal("existing destination changed")
	}
	if left := stagedUploads(t, h); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
}

func TestFileWriteChunkOrderAndDuplicates(t *testing.T) {
	h := chunkFixture(t)
	body := []byte("0123456789abcdef")
	job := func(from, to int64) *nexus.Job {
		return chunkJob("up", "f.bin", 16, from, body[from:to], hexSum(body))
	}
	if err := refuseChunk(t, h, job(4, 8), "out_of_order"); !strings.Contains(err.Error(), `"next_offset":0`) {
		t.Fatal(err)
	}
	if len(stagedUploads(t, h)) != 0 {
		t.Fatal("an out-of-order first chunk created staging")
	}
	mustChunk(t, h, job(0, 4))
	if err := refuseChunk(t, h, job(8, 12), "out_of_order"); !strings.Contains(err.Error(), `"next_offset":4`) {
		t.Fatal(err)
	}
	if r := mustChunk(t, h, job(0, 4)); r.NextOffset != 4 {
		t.Fatalf("duplicate = %+v", r)
	}
	// Overlap: a chunk interrupted halfway is completed by its resend, here
	// through a new handler, as after a worker restart.
	restarted := NewFileWriteChunkHandler(h.WorkspaceDir)
	restarted.freeBytes = h.freeBytes
	if r := mustChunk(t, restarted, job(2, 8)); r.NextOffset != 8 {
		t.Fatalf("overlap = %+v", r)
	}
	refuseChunk(t, h, chunkJob("up", "f.bin", 16, 0, []byte("WRONG"), ""), "chunk_conflict")
	if r := mustChunk(t, h, job(8, 16)); !r.Complete {
		t.Fatalf("final = %+v", r)
	}
	if got, _ := os.ReadFile(filepath.Join(h.WorkspaceDir, "f.bin")); !bytes.Equal(got, body) {
		t.Fatalf("content = %q", got)
	}
}

func TestFileWriteChunkHashMismatchLeavesNothing(t *testing.T) {
	h := chunkFixture(t)
	mustChunk(t, h, chunkJob("up", "d/f.bin", 8, 0, []byte("abcd"), ""))
	refuseChunk(t, h, chunkJob("up", "d/f.bin", 8, 4, []byte("efgh"), hexSum([]byte("other"))), "sha256_mismatch")
	if _, err := os.Lstat(filepath.Join(h.WorkspaceDir, "d/f.bin")); !os.IsNotExist(err) {
		t.Fatalf("destination exists: %v", err)
	}
	if left := stagedUploads(t, h); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	if r := mustChunk(t, h, chunkJob("up", "d/f.bin", 8, 0, []byte("abcdefgh"), hexSum([]byte("abcdefgh")))); !r.Complete {
		t.Fatalf("restart after mismatch = %+v", r)
	}
	if r := mustChunk(t, h, chunkJob("empty", "empty.bin", 0, 0, nil, hexSum(nil))); !r.Complete {
		t.Fatalf("empty file = %+v", r)
	}
}

func TestFileWriteChunkRefusesInvalidRequests(t *testing.T) {
	h := chunkFixture(t)
	h.RequiredQueue = "jobs:v1:shell:org_synthetic:node:synthetic"
	valid := func() *nexus.Job {
		j := chunkJob("up", "f.bin", 8, 0, []byte("abcd"), "")
		j.SourceQueue = h.RequiredQueue
		return j
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(h.WorkspaceDir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ key, value, reason string }{
		{"upload_id", "", "invalid_upload_id"},
		{"upload_id", "../x", "invalid_upload_id"},
		{"dest_path", "", "invalid_dest_path"},
		{"dest_path", "../f.bin", "invalid_dest_path"},
		{"dest_path", "/tmp/f.bin", "invalid_dest_path"},
		{"dest_path", "link", "invalid_dest_path"},
		{"dest_path", "link/f.bin", "invalid_dest_path"},
		{"dest_path", ".citadel-uploads/f.bin", "invalid_dest_path"},
		{"dest_path", ".Citadel-Uploads", "invalid_dest_path"},
		{"total_size", "-1", "invalid_total_size"},
		{"total_size", strconv.FormatInt(fileWriteChunkMaxTotal+1, 10), "invalid_total_size"},
		{"offset", "9", "invalid_offset"},
		{"offset", "1.5", "invalid_offset"},
		{"offset", "6", "invalid_chunk_size"},
		{"content", "", "invalid_chunk_size"},
		{"content", "synthetic!", "invalid_content"},
		{"content", strings.Repeat("A", base64.StdEncoding.EncodedLen(fileWriteChunkMaxBytes)+4), "invalid_chunk_size"},
		{"expected_sha256", "abcd", "invalid_sha256"},
		{"offset", "4", "invalid_sha256"}, // the final chunk needs the digest
	} {
		job := valid()
		job.Payload[tc.key] = tc.value
		refuseChunk(t, h, job, tc.reason)
	}
	shared := valid()
	shared.SourceQueue = "jobs:v1:shell:org_synthetic"
	refuseChunk(t, h, shared, "invalid_source_queue")
	h.freeBytes = func(string) (uint64, error) { return objectPullHeadroom(8) + 7, nil }
	refuseChunk(t, h, valid(), "insufficient_space")
	h.Enabled = func() bool { return false }
	refuseChunk(t, h, valid(), "files_disabled")
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatal("a refused chunk wrote outside the workspace")
	}
}

func TestFileWriteChunkStagingLinkIsNotFollowed(t *testing.T) {
	h := chunkFixture(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(h.WorkspaceDir, fileWriteChunkDir)); err != nil {
		t.Fatal(err)
	}
	refuseChunk(t, h, chunkJob("up", "f.bin", 8, 0, []byte("abcd"), ""), "staging_unavailable")
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatal("staging followed a link out of the workspace")
	}
}

func TestFileWriteChunkRevocationAndCancelBeforePublish(t *testing.T) {
	h := chunkFixture(t)
	body := []byte("abcdefgh")
	job := chunkJob("up", "f.bin", 8, 0, body, hexSum(body))
	calls := 0
	h.Enabled = func() bool { calls++; return calls == 1 }
	refuseChunk(t, h, job, "files_disabled")
	h.Enabled = nil
	if _, err := h.Execute(JobContext{CancelRequested: func() bool { return true }}, job); err == nil || !strings.Contains(err.Error(), "cancelled_or_timeout") {
		t.Fatalf("cancel = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(h.WorkspaceDir, "f.bin")); !os.IsNotExist(err) {
		t.Fatalf("published anyway: %v", err)
	}
	if r := mustChunk(t, h, job); !r.Complete {
		t.Fatalf("resend = %+v", r)
	}
}

func TestFileWriteChunkBusyLimitAndSweep(t *testing.T) {
	h := chunkFixture(t)
	mustChunk(t, h, chunkJob("up0", "f.bin", 8, 0, []byte("abcd"), ""))
	first := stagedUploads(t, h)[0]
	root, err := os.OpenRoot(h.WorkspaceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	held, err := openChunkStaging(root, filepath.Base(first), false)
	if err != nil {
		t.Fatal(err)
	}
	refuseChunk(t, h, chunkJob("up0", "f.bin", 8, 4, []byte("efgh"), hexSum([]byte("abcdefgh"))), "upload_busy")

	for i := 1; i < fileWriteChunkMaxUploads; i++ {
		mustChunk(t, h, chunkJob("up"+strconv.Itoa(i), "f.bin", 8, 0, []byte("abcd"), ""))
	}
	extra := chunkJob("extra", "f.bin", 8, 0, []byte("abcd"), "")
	refuseChunk(t, h, extra, "too_many_uploads")

	old := time.Now().Add(-fileWriteChunkStaleAfter - time.Hour)
	if err := os.Chtimes(first, old, old); err != nil {
		t.Fatal(err)
	}
	refuseChunk(t, h, extra, "too_many_uploads") // stale but in use
	held.Close()
	mustChunk(t, h, extra)
	if _, err := os.Lstat(first); !os.IsNotExist(err) {
		t.Fatalf("stale upload kept: %v", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// The received part of a multi-GiB upload is a sparse staged file here, so the
// test covers the full-size verify without writing gigabytes.
func TestFileWriteChunkMultiGiBMemoryIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("hashes several GiB")
	}
	h := chunkFixture(t)
	const chunk, total = fileWriteChunkMaxBytes, int64(2<<30) + 2*fileWriteChunkMaxBytes
	zero := make([]byte, chunk)
	want := sha256.New()
	if _, err := io.CopyN(want, zeroReader{}, total); err != nil {
		t.Fatal(err)
	}
	mustChunk(t, h, chunkJob("big", "big.bin", total, 0, zero, ""))
	if err := os.Truncate(stagedUploads(t, h)[0], total-chunk); err != nil {
		t.Fatal(err)
	}
	job := chunkJob("big", "big.bin", total, total-chunk, zero, hex.EncodeToString(want.Sum(nil)))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if r := mustChunk(t, h, job); !r.Complete || r.Size != total {
		t.Fatalf("reply = %+v", r)
	}
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 2*chunk {
		t.Fatalf("final chunk allocated %d bytes", used)
	}
}
