package jobs

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

const (
	fileWriteChunkMaxBytes   = 8 << 20
	fileWriteChunkMaxTotal   = int64(16) << 30
	fileWriteChunkMaxUploads = 32
	fileWriteChunkStaleAfter = 24 * time.Hour

	// fileWriteChunkDir holds unfinished uploads beneath the workspace root.
	// The file walkers skip it, and no upload may publish into it.
	fileWriteChunkDir = ".citadel-uploads"
)

var (
	errChunkUploadBusy     = errors.New("upload busy")
	errChunkTooManyUploads = errors.New("too many uploads")
	fileWriteChunkID       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// FileWriteChunkHandler assembles a large file from ordered chunks and
// publishes it once, after checking its size and SHA-256. The staged file's
// length is the only upload state, so a resent chunk is always safe and an
// upload survives a worker restart. See docs/file-write-chunk.md.
type FileWriteChunkHandler struct {
	WorkspaceDir  string
	RequiredQueue string // exact per-node queue; empty only in direct tests or a pinned storage source
	Disabled      bool
	Enabled       func() bool

	freeBytes        func(string) (uint64, error) // test seam
	storageOnce      sync.Once
	storageAvailable bool
}

func NewFileWriteChunkHandler(workspace string) *FileWriteChunkHandler {
	return &FileWriteChunkHandler{WorkspaceDir: workspace}
}

// Configured reports whether the workspace supports create-only publication.
func (h *FileWriteChunkHandler) Configured() bool {
	h.storageOnce.Do(func() { h.storageAvailable = fileFetchStorageSupported(h.WorkspaceDir) })
	return h.storageAvailable
}

// fileWriteChunkError carries a fixed reason and, for out_of_order, the offset
// the node expects next. It never carries payload, path or filesystem text.
type fileWriteChunkError struct {
	reason     string
	nextOffset int64
}

func (e *fileWriteChunkError) Error() string {
	if e.reason == "out_of_order" {
		return fmt.Sprintf(`{"reason":%q,"message":"FILE_WRITE_CHUNK refused","next_offset":%d}`, e.reason, e.nextOffset)
	}
	return fmt.Sprintf(`{"reason":%q,"message":"FILE_WRITE_CHUNK refused"}`, e.reason)
}

func (e *fileWriteChunkError) transferRefusalReason() string { return e.reason }

func chunkRefusal(reason string) error { return &fileWriteChunkError{reason: reason} }

type fileWriteChunkRequest struct {
	dest          string
	offset, total int64
	data, sum     []byte // sum is nil when a non-final chunk omits the digest
	staging       string
}

func (r *fileWriteChunkRequest) final() bool { return r.offset+int64(len(r.data)) == r.total }

func parseFileWriteChunk(p map[string]string) (*fileWriteChunkRequest, error) {
	r := &fileWriteChunkRequest{dest: p["dest_path"]}
	id := p["upload_id"]
	if !fileWriteChunkID.MatchString(id) {
		return nil, chunkRefusal("invalid_upload_id")
	}
	first, _, _ := strings.Cut(r.dest, "/")
	if r.dest == "." || !filepath.IsLocal(r.dest) || strings.ContainsAny(r.dest, "\\:\x00") ||
		filepath.ToSlash(filepath.Clean(r.dest)) != r.dest || strings.EqualFold(first, fileWriteChunkDir) {
		return nil, chunkRefusal("invalid_dest_path")
	}
	var err error
	if r.total, err = strconv.ParseInt(p["total_size"], 10, 64); err != nil || r.total < 0 || r.total > fileWriteChunkMaxTotal {
		return nil, chunkRefusal("invalid_total_size")
	}
	if r.offset, err = strconv.ParseInt(p["offset"], 10, 64); err != nil || r.offset < 0 || r.offset > r.total {
		return nil, chunkRefusal("invalid_offset")
	}
	// Bound the encoded form first, so an oversized chunk is never decoded.
	if len(p["content"]) > base64.StdEncoding.EncodedLen(fileWriteChunkMaxBytes) {
		return nil, chunkRefusal("invalid_chunk_size")
	}
	if r.data, err = base64.StdEncoding.DecodeString(p["content"]); err != nil {
		return nil, chunkRefusal("invalid_content")
	}
	n := int64(len(r.data))
	if n > fileWriteChunkMaxBytes || n > r.total-r.offset || (n == 0 && r.total != 0) {
		return nil, chunkRefusal("invalid_chunk_size")
	}
	if raw := p["expected_sha256"]; raw != "" || r.final() {
		if r.sum, err = hex.DecodeString(raw); err != nil || len(r.sum) != sha256.Size {
			return nil, chunkRefusal("invalid_sha256")
		}
	}
	// The staging name binds the upload to its destination and size, so an id
	// reused for another file can never continue someone else's bytes.
	key := sha256.Sum256([]byte(id + "\x00" + r.dest + "\x00" + strconv.FormatInt(r.total, 10)))
	r.staging = hex.EncodeToString(key[:])
	return r, nil
}

func (h *FileWriteChunkHandler) filesDisabled() bool {
	return (h.Enabled != nil && !h.Enabled()) || (h.Enabled == nil && h.Disabled)
}

// Execute accepts upload_id, dest_path, total_size, offset, content (base64)
// and expected_sha256 (required on the chunk that reaches total_size).
func (h *FileWriteChunkHandler) Execute(ctx JobContext, job *nexus.Job) ([]byte, error) {
	if h.RequiredQueue != "" && job.SourceQueue != h.RequiredQueue {
		return nil, chunkRefusal("invalid_source_queue")
	}
	if h.filesDisabled() {
		return nil, chunkRefusal("files_disabled")
	}
	r, err := parseFileWriteChunk(job.Payload)
	if err != nil {
		return nil, err
	}
	if h.WorkspaceDir == "" {
		return nil, chunkRefusal("workspace_unavailable")
	}
	workspace, err := filepath.Abs(h.WorkspaceDir)
	if err != nil {
		return nil, chunkRefusal("workspace_unavailable")
	}
	if denyBotProfiles(filepath.Join(workspace, filepath.FromSlash(r.dest))) != nil {
		return nil, chunkRefusal("invalid_dest_path")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, chunkRefusal("workspace_unavailable")
	}
	defer root.Close()
	if err := objectPullEnsureParent(root, r.dest); err != nil {
		return nil, chunkRefusal("invalid_dest_path")
	}
	info, err := root.Lstat(r.dest)
	if (err == nil && !info.Mode().IsRegular()) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		return nil, chunkRefusal("invalid_dest_path")
	}
	published := err == nil

	staging, err := openChunkStaging(root, r.staging, r.offset == 0 && !(published && r.sum != nil))
	switch {
	case err == nil:
		defer staging.Close()
	case errors.Is(err, errChunkUploadBusy):
		return nil, chunkRefusal("upload_busy")
	case errors.Is(err, errChunkTooManyUploads):
		return nil, chunkRefusal("too_many_uploads")
	case !errors.Is(err, os.ErrNotExist):
		return nil, chunkRefusal("staging_unavailable")
	}
	// With the digest known, an existing destination settles the upload now. It
	// is how a sender that lost the final reply learns the upload succeeded.
	if published && r.sum != nil {
		return h.settleExisting(root, staging, r)
	}
	if staging == nil {
		return nil, &fileWriteChunkError{reason: "out_of_order"}
	}
	received, err := h.store(workspace, staging, r)
	if err != nil {
		return nil, err
	}
	if !r.final() {
		return r.result(received, false)
	}
	return h.publish(ctx, root, staging, r)
}

// store appends the part of the chunk the node does not have yet. Bytes it
// already has must be identical, so a resend never changes staged content.
func (h *FileWriteChunkHandler) store(workspace string, staging *chunkStaging, r *fileWriteChunkRequest) (int64, error) {
	info, err := staging.Stat()
	if err != nil {
		return 0, chunkRefusal("staging_unavailable")
	}
	size := info.Size()
	if size > r.total {
		staging.remove()
		return 0, chunkRefusal("size_mismatch")
	}
	if r.offset > size {
		return 0, &fileWriteChunkError{reason: "out_of_order", nextOffset: size}
	}
	have := min(size-r.offset, int64(len(r.data)))
	buf := make([]byte, 64<<10)
	for at := int64(0); at < have; {
		part := buf[:min(int64(len(buf)), have-at)]
		if _, err := staging.ReadAt(part, r.offset+at); err != nil {
			return 0, chunkRefusal("staging_unavailable")
		}
		if !bytes.Equal(part, r.data[at:at+int64(len(part))]) {
			return 0, chunkRefusal("chunk_conflict")
		}
		at += int64(len(part))
	}
	missing := r.data[have:]
	if len(missing) > 0 {
		probe := h.freeBytes
		if probe == nil {
			probe = defaultAvailableDiskBytes
		}
		available, err := probe(workspace)
		if err != nil {
			return 0, chunkRefusal("free_space_unavailable")
		}
		if available < uint64(r.total-size)+objectPullHeadroom(r.total) {
			return 0, chunkRefusal("insufficient_space")
		}
		if _, err := staging.WriteAt(missing, size); err != nil {
			return 0, chunkRefusal("write_failed")
		}
	}
	// Sync even when nothing was missing: the earlier attempt may have failed
	// between its write and its sync.
	if err := staging.Sync(); err != nil {
		return 0, chunkRefusal("write_failed")
	}
	return size + int64(len(missing)), nil
}

// publish checks the whole staged file and links that inode to the destination.
func (h *FileWriteChunkHandler) publish(ctx JobContext, root *os.Root, staging *chunkStaging, r *fileWriteChunkRequest) ([]byte, error) {
	hash := sha256.New()
	src := &cancellableReader{ctx: ctx, r: io.NewSectionReader(staging, 0, r.total+1)}
	n, err := io.CopyBuffer(hash, src, make([]byte, 256<<10))
	if ctx.Context().Err() != nil || ctx.CancelRequestedNow() {
		return nil, chunkRefusal("cancelled_or_timeout")
	}
	if err != nil {
		return nil, chunkRefusal("staging_unavailable")
	}
	if n != r.total || !bytes.Equal(hash.Sum(nil), r.sum) {
		staging.remove()
		return nil, chunkRefusal("sha256_mismatch")
	}
	if h.filesDisabled() {
		return nil, chunkRefusal("files_disabled")
	}
	if err := objectPullPublish(root, staging.File, r.dest); err != nil {
		if errors.Is(err, os.ErrExist) {
			return h.settleExisting(root, staging, r)
		}
		return nil, chunkRefusal("publish_failed")
	}
	staging.remove()
	ctx.Log("info", "FILE_WRITE_CHUNK completed (%d bytes)", r.total)
	return r.result(r.total, true)
}

// settleExisting applies write-once: the same content is success, anything
// else is refused. Either way the staged copy has no further use.
func (h *FileWriteChunkHandler) settleExisting(root *os.Root, staging *chunkStaging, r *fileWriteChunkRequest) ([]byte, error) {
	if staging != nil {
		staging.remove()
	}
	if !objectPullExistingMatches(root, r.dest, r.total, r.sum) {
		return nil, chunkRefusal("destination_exists")
	}
	return r.result(r.total, true)
}

func (r *fileWriteChunkRequest) result(next int64, complete bool) ([]byte, error) {
	out := map[string]any{"path": r.dest, "next_offset": next, "complete": complete}
	if complete {
		out["size"], out["sha256"] = r.total, hex.EncodeToString(r.sum)
	}
	return json.Marshal(out)
}

type cancellableReader struct {
	ctx JobContext
	r   io.Reader
}

func (c *cancellableReader) Read(p []byte) (int, error) {
	if c.ctx.Context().Err() != nil || c.ctx.CancelRequestedNow() {
		return 0, os.ErrDeadlineExceeded
	}
	return c.r.Read(p)
}

// Capabilities puts chunks on the heavy lane: it runs one job at a time, which
// bounds decoded chunks in memory, and the final hash can take a while.
func (*FileWriteChunkHandler) Capabilities() JobCapabilities {
	return JobCapabilities{CooperativeCancel: true, Lane: LaneHeavy}
}

var _ JobHandler = (*FileWriteChunkHandler)(nil)
