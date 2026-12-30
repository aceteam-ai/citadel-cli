package serve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/stream/input"
	"github.com/fsnotify/fsnotify"
)

const (
	tailPoll       = time.Second
	tailChunk      = 64 << 10
	maxRotatedScan = 4096
	maxPrefixBytes = 4096
)

// tailer follows one allowlisted file. Its position is (inode, offset), and
// the offset only ever moves past a complete line. On rotation it drains the
// old descriptor to EOF before switching; on restart it finds a rotated
// predecessor in the same directory by inode and drains that first.
type tailer struct {
	idx     int
	path    string
	start   *Position
	maxLine int
	out     chan<- item
	stats   *sourceStats
	wake    chan struct{}
	poll    time.Duration
}

type lineReader struct {
	f           *os.File
	ino         uint64
	off         int64 // just past the last complete line handed on
	read        int64 // descriptor position
	buf         []byte
	discarding  bool
	prefixBytes int64
	prefixHash  string
}

func (t *tailer) run(ctx context.Context) error {
	if t.poll == 0 {
		t.poll = tailPoll
	}
	t.wake = make(chan struct{}, 1)
	if w, err := fsnotify.NewWatcher(); err == nil {
		defer w.Close()
		if err := w.Add(filepath.Dir(t.path)); err == nil {
			go t.forward(ctx, w)
		}
	}
	r, err := t.initial(ctx)
	if err != nil {
		return err
	}
	defer func() { r.f.Close() }()
	if err := send(ctx, t.out, item{source: t.idx, positionOnly: true, pos: t.position(r, r.off)}); err != nil {
		return err
	}
	ticker := time.NewTicker(t.poll)
	defer ticker.Stop()
	for {
		if err := t.readAvailable(ctx, r); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.wake:
		case <-ticker.C:
		}
		next, err := t.checkRotation(ctx, r)
		if err != nil {
			return err
		}
		r = next
	}
}

func (t *tailer) forward(ctx context.Context, w *fsnotify.Watcher) {
	base := filepath.Base(t.path)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if filepath.Base(ev.Name) == base {
				t.poke()
			}
		case _, ok := <-w.Errors:
			if !ok {
				return
			}
			t.poke()
		}
	}
}

func (t *tailer) poke() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// open opens the allowlisted path read-only through an os.Root on its
// directory, refusing a symlinked or non-regular leaf.
func (t *tailer) open(name string) (*os.File, uint64, error) {
	root, err := os.OpenRoot(filepath.Dir(t.path))
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	f, err := input.OpenRegular(root, name)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	ino, ok := fileInode(info)
	if !ok {
		f.Close()
		return nil, 0, errors.New("file inode unavailable")
	}
	return f, ino, nil
}

func (t *tailer) initial(ctx context.Context) (*lineReader, error) {
	base := filepath.Base(t.path)
	cur, curIno, curErr := t.open(base)
	if t.start != nil && t.start.Path == t.path && t.start.Inode != 0 {
		if curErr == nil && curIno == t.start.Inode && matchesPrefix(cur, *t.start) {
			if size := fileSize(cur); size < t.start.Offset {
				t.stats.gap(GapTruncated)
				return &lineReader{f: cur, ino: curIno}, nil
			}
			if _, err := cur.Seek(t.start.Offset, io.SeekStart); err != nil {
				cur.Close()
				return nil, err
			}
			return &lineReader{f: cur, ino: curIno, off: t.start.Offset, read: t.start.Offset, prefixBytes: t.start.PrefixBytes, prefixHash: t.start.PrefixSHA256}, nil
		}
		if err := t.drainPredecessor(ctx); err != nil {
			if curErr == nil {
				cur.Close()
			}
			return nil, err
		}
		if curErr == nil {
			return &lineReader{f: cur, ino: curIno}, nil
		}
		return t.waitForFile(ctx)
	}
	if curErr == nil {
		size := fileSize(cur)
		if _, err := cur.Seek(size, io.SeekStart); err != nil {
			cur.Close()
			return nil, err
		}
		t.stats.gap(GapStartedAtEOF)
		return &lineReader{f: cur, ino: curIno, off: size, read: size}, nil
	}
	// A file that appears after the stream started is entirely new data.
	return t.waitForFile(ctx)
}

// The prefix is immutable while a log grows. It distinguishes a checkpointed
// file from a later file that happens to receive the same inode. Older
// checkpoints without an anchor cannot safely resume a predecessor.
//
// A checkpoint at offset 0 (a file that was empty when it was recorded) has
// nothing to anchor and matches any file with its inode: every byte of such a
// file is unread, so reading it from the start loses and repeats nothing.
func matchesPrefix(f *os.File, p Position) bool {
	if p.Offset == 0 && p.PrefixBytes == 0 && p.PrefixSHA256 == "" {
		return true
	}
	if p.Offset <= 0 || p.PrefixBytes <= 0 || p.PrefixBytes > maxPrefixBytes || p.PrefixBytes > p.Offset || len(p.PrefixSHA256) != sha256.Size*2 {
		return false
	}
	buf := make([]byte, p.PrefixBytes)
	if _, err := f.ReadAt(buf, 0); err != nil {
		return false
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]) == p.PrefixSHA256
}

func (t *tailer) position(r *lineReader, offset int64) Position {
	if n := min(offset, maxPrefixBytes); n > 0 && n > r.prefixBytes {
		buf := make([]byte, n)
		if _, err := r.f.ReadAt(buf, 0); err == nil {
			sum := sha256.Sum256(buf)
			r.prefixBytes, r.prefixHash = n, hex.EncodeToString(sum[:])
		} else {
			r.prefixBytes, r.prefixHash = 0, ""
		}
	}
	return Position{Path: t.path, Inode: r.ino, Offset: offset, PrefixBytes: r.prefixBytes, PrefixSHA256: r.prefixHash}
}

// drainPredecessor reads the rest of the file the checkpoint pointed at, if
// it is still in the same directory under a rotation name of the allowlisted
// file ("auth.log.1", "auth.log-20261209"). Only such names are candidates:
// an inode number can be reused, and an unrelated file in the directory was
// never allowlisted.
func (t *tailer) drainPredecessor(ctx context.Context) error {
	dir := filepath.Dir(t.path)
	base := filepath.Base(t.path)
	entries, err := os.ReadDir(dir)
	if err == nil {
		for i, e := range entries {
			if i >= maxRotatedScan {
				break
			}
			if !strings.HasPrefix(e.Name(), base+".") && !strings.HasPrefix(e.Name(), base+"-") {
				continue
			}
			info, err := os.Lstat(filepath.Join(dir, e.Name()))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if ino, ok := fileInode(info); !ok || ino != t.start.Inode {
				continue
			}
			f, ino, err := t.open(e.Name())
			if err != nil || ino != t.start.Inode || !matchesPrefix(f, *t.start) {
				if f != nil {
					f.Close()
				}
				continue
			}
			defer f.Close()
			if fileSize(f) < t.start.Offset {
				t.stats.gap(GapRotatedWhileStopped)
				return nil
			}
			if _, err := f.Seek(t.start.Offset, io.SeekStart); err != nil {
				return err
			}
			r := &lineReader{f: f, ino: ino, off: t.start.Offset, read: t.start.Offset, prefixBytes: t.start.PrefixBytes, prefixHash: t.start.PrefixSHA256}
			if err := t.readAvailable(ctx, r); err != nil {
				return err
			}
			return t.flushPartial(ctx, r)
		}
	}
	t.stats.gap(GapRotatedWhileStopped)
	return nil
}

func (t *tailer) waitForFile(ctx context.Context) (*lineReader, error) {
	ticker := time.NewTicker(t.poll)
	defer ticker.Stop()
	for {
		if f, ino, err := t.open(filepath.Base(t.path)); err == nil {
			return &lineReader{f: f, ino: ino}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.wake:
		case <-ticker.C:
		}
	}
}

func fileSize(f *os.File) int64 {
	info, err := f.Stat()
	if err != nil {
		return 0
	}
	return info.Size()
}

// checkRotation switches to a new inode at the path after draining the old
// descriptor, or rewinds after a copytruncate. A missing path keeps reading
// the open descriptor until a new file appears.
func (t *tailer) checkRotation(ctx context.Context, r *lineReader) (*lineReader, error) {
	info, err := os.Lstat(t.path)
	if err != nil || !info.Mode().IsRegular() {
		return r, nil
	}
	ino, ok := fileInode(info)
	if !ok {
		return r, nil
	}
	if ino == r.ino {
		if info.Size() < r.read {
			t.stats.gap(GapTruncated)
			if _, err := r.f.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			r.off, r.read, r.buf, r.discarding = 0, 0, nil, false
			r.prefixBytes, r.prefixHash = 0, ""
		}
		return r, nil
	}
	next, nextIno, err := t.open(filepath.Base(t.path))
	if err != nil {
		return r, nil
	}
	if nextIno != ino {
		next.Close()
		return r, nil
	}
	if err := t.readAvailable(ctx, r); err != nil {
		next.Close()
		return nil, err
	}
	if err := t.flushPartial(ctx, r); err != nil {
		next.Close()
		return nil, err
	}
	r.f.Close()
	t.stats.gap(GapRotated)
	return &lineReader{f: next, ino: nextIno}, nil
}

// readAvailable hands on every complete line up to EOF.
func (t *tailer) readAvailable(ctx context.Context, r *lineReader) error {
	chunk := make([]byte, tailChunk)
	for {
		n, err := r.f.Read(chunk)
		if n > 0 {
			r.read += int64(n)
			r.buf = append(r.buf, chunk[:n]...)
			if err := t.split(ctx, r); err != nil {
				return err
			}
		}
		if err == io.EOF || n == 0 {
			t.stats.setLag(fileSize(r.f) - r.off)
			return nil
		}
		if err != nil {
			t.stats.setErr("read failed")
			return nil
		}
	}
}

func (t *tailer) split(ctx context.Context, r *lineReader) error {
	for {
		i := bytes.IndexByte(r.buf, '\n')
		if i < 0 {
			break
		}
		start := r.off
		line := r.buf[:i]
		r.off += int64(i + 1)
		r.buf = r.buf[i+1:]
		if r.discarding {
			r.discarding = false
			continue
		}
		if err := t.emit(ctx, r, line, start, len(line) > t.maxLine); err != nil {
			return err
		}
	}
	if !r.discarding && len(r.buf) > t.maxLine {
		// An oversize line is refused once, at the offset where it starts;
		// the rest of it is skipped up to its newline.
		start := r.off
		if err := t.emitAt(ctx, r, r.buf, start, true, start); err != nil {
			return err
		}
		r.off += int64(len(r.buf))
		r.buf = nil
		r.discarding = true
	} else if r.discarding {
		r.off += int64(len(r.buf))
		r.buf = nil
	}
	if cap(r.buf) > 2*(t.maxLine+tailChunk) {
		r.buf = append([]byte(nil), r.buf...)
	}
	return nil
}

// flushPartial hands on a final unterminated line of a file that will not
// grow again (it was rotated away).
func (t *tailer) flushPartial(ctx context.Context, r *lineReader) error {
	if len(r.buf) == 0 || r.discarding {
		r.buf, r.discarding = nil, false
		return nil
	}
	start := r.off
	line := r.buf
	r.off += int64(len(line))
	r.buf = nil
	return t.emit(ctx, r, line, start, len(line) > t.maxLine)
}

func (t *tailer) emit(ctx context.Context, r *lineReader, line []byte, start int64, oversize bool) error {
	return t.emitAt(ctx, r, line, start, oversize, r.off)
}

// fileLineRef names a file line by inode and the byte offset it starts at.
func fileLineRef(ino uint64, start int64) string {
	return strconv.FormatUint(ino, 10) + ":" + strconv.FormatInt(start, 10)
}

func (t *tailer) emitAt(ctx context.Context, r *lineReader, line []byte, start int64, oversize bool, resume int64) error {
	if oversize && len(line) > deadLetterPrefix {
		line = line[:deadLetterPrefix]
	}
	t.stats.readOne()
	return send(ctx, t.out, item{
		source:   t.idx,
		line:     string(line),
		oversize: oversize,
		pos:      t.position(r, resume),
		ref:      fileLineRef(r.ino, start),
		at:       time.Now(),
	})
}
