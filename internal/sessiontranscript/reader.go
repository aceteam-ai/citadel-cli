package sessiontranscript

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
)

var sessionUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Reader pages one session's transcript. It is safe to use from one
// goroutine at a time.
type Reader struct {
	harness, id string
	src         Source
	// db is the backend of an opencode reader and adb of an Antigravity
	// reader; src is nil then.
	db         *OpencodeDB
	adb        *AntigravityDB
	ad         *adapter
	readBudget int64
	// turnCap and pageCap are the per call page caps. They start at the
	// package maxima and SetLimits can only lower them.
	turnCap, pageCap int

	headDone bool
	headBad  bool
	// bufHigh is the most bytes After ever held for one unfinished line. Tests
	// read it to prove the buffer cap.
	bufHigh int
}

// NewReader binds a source to one harness session. The id must be the
// session identifier from the lane binding, in canonical form.
func NewReader(harness, id string, src Source) (*Reader, error) {
	ad, err := adapterFor(harness)
	if err != nil {
		return nil, err
	}
	if ad.parse == nil {
		// A database harness has no line parser; NewDBReader opens it.
		return nil, ErrHarness
	}
	id = strings.ToLower(id)
	if !sessionUUID.MatchString(id) || src == nil {
		return nil, ErrRefused
	}
	return &Reader{harness: harness, id: id, src: src, ad: ad, readBudget: defaultReadBudget, turnCap: MaxPageTurns, pageCap: MaxPageBytes}, nil
}

// MinPageBytes is the smallest page cap SetLimits accepts. It leaves room for
// the page envelope plus a clipped turn.
const MinPageBytes = 4 << 10

// SetLimits lowers the page caps for later calls. A value outside 1..MaxPageTurns
// or MinPageBytes..MaxPageBytes is refused, so a caller can never raise a cap.
func (r *Reader) SetLimits(maxTurns, maxPageBytes int) error {
	if maxTurns < 1 || maxTurns > MaxPageTurns || maxPageBytes < MinPageBytes || maxPageBytes > MaxPageBytes {
		return ErrRefused
	}
	r.turnCap, r.pageCap = maxTurns, maxPageBytes
	return nil
}

// MinReadBudget is the smallest per-call read budget SetReadBudget accepts.
const MinReadBudget = 1 << 20

// SetReadBudget lowers the file bytes one Before or After call may read. It
// can only lower the default, so a remote caller path can use a tighter bound
// than the local command.
func (r *Reader) SetReadBudget(n int64) error {
	if n < MinReadBudget || n > defaultReadBudget {
		return ErrRefused
	}
	r.readBudget = n
	return nil
}

type budget struct{ left int64 }

func (r *Reader) read(b *budget, off int64, n int) ([]byte, bool, error) {
	if b.left <= 0 || n <= 0 {
		return nil, false, nil
	}
	if int64(n) > b.left {
		n = int(b.left)
	}
	buf := make([]byte, n)
	got, err := r.src.ReadAt(buf, off)
	b.left -= int64(got)
	if got < n && (err == nil || errors.Is(err, io.EOF)) {
		// The file shrank under us.
		return nil, false, ErrUnavailable
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, ErrUnavailable
	}
	return buf, true, nil
}

func (r *Reader) newPage() Page {
	return Page{Harness: r.harness, SessionID: r.id, AdapterVersion: r.ad.tag, Turns: []Turn{}}
}

// checkHead reads the first line of a file when the adapter records its
// schema version there. The prefix of an append-only file never changes, so
// the answer is cached.
func (r *Reader) checkHead() {
	if r.headDone || r.ad.head == nil {
		return
	}
	r.headDone = true
	size, err := r.src.Size()
	if err != nil {
		return
	}
	b := &budget{left: maxHeadBytes}
	var line []byte
	for off := int64(0); off < size && int64(len(line)) < maxHeadBytes; {
		n := int(min64(chunkBytes, size-off))
		data, ok, err := r.read(b, off, n)
		if err != nil || !ok {
			return
		}
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line = append(line, data[:i]...)
			break
		}
		line = append(line, data...)
		off += int64(n)
	}
	if v := r.ad.head(line); v != "" && !r.ad.supported(v) {
		r.headBad = true
	}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func (p *Page) degrade(reason string) {
	p.Degraded = true
	if p.DegradedReason == "" || reason == ReasonVersion {
		p.DegradedReason = reason
	}
}

// lastNewline finds the final '\n' by reading backwards from size. Bytes
// after it are an incomplete line and are never returned.
func (r *Reader) lastNewline(size int64, b *budget) (pos int64, found, exhausted bool, err error) {
	end := size
	for end > 0 {
		n := int(min64(chunkBytes, end))
		data, ok, e := r.read(b, end-int64(n), n)
		if e != nil {
			return 0, false, false, e
		}
		if !ok {
			return 0, false, true, nil
		}
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			return end - int64(n) + int64(i), true, false, nil
		}
		end -= int64(n)
	}
	return 0, false, false, nil
}

type line struct {
	start    int64
	data     []byte
	oversize bool
}

// backIter yields complete lines from newest to oldest, holding at most one
// line of at most maxLineBytes. A longer line is discarded as it is read and
// reported as oversize.
type backIter struct {
	r          *Reader
	b          *budget
	buf        []byte // bytes of [bufStart, lineEnd)
	bufStart   int64
	lineEnd    int64
	discard    bool
	discardPos int64
	finished   bool
	done       bool
	exhausted  bool
}

func (it *backIter) next() (line, bool, error) {
	if it.done || it.exhausted {
		return line{}, false, nil
	}
	for {
		if it.discard {
			if it.discardPos == 0 {
				it.discard, it.done = false, true
				return line{start: 0, oversize: true}, true, nil
			}
			n := int(min64(chunkBytes, it.discardPos))
			base := it.discardPos - int64(n)
			data, ok, err := it.r.read(it.b, base, n)
			if err != nil {
				return line{}, false, err
			}
			if !ok {
				it.exhausted = true
				return line{}, false, nil
			}
			if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
				it.discard = false
				it.buf, it.bufStart, it.lineEnd = data[:i], base, base+int64(i)
				return line{start: base + int64(i) + 1, oversize: true}, true, nil
			}
			it.discardPos = base
			continue
		}
		if i := bytes.LastIndexByte(it.buf, '\n'); i >= 0 {
			start := it.bufStart + int64(i) + 1
			out := it.buf[i+1:]
			it.buf, it.lineEnd = it.buf[:i], it.bufStart+int64(i)
			if len(out) > maxLineBytes {
				return line{start: start, oversize: true}, true, nil
			}
			return line{start: start, data: out}, true, nil
		}
		if it.bufStart == 0 {
			out := it.buf
			it.buf, it.done = nil, true
			if len(out) > maxLineBytes {
				return line{start: 0, oversize: true}, true, nil
			}
			return line{start: 0, data: out}, true, nil
		}
		if len(it.buf) > maxLineBytes {
			it.discard, it.discardPos, it.buf = true, it.bufStart, nil
			continue
		}
		n := int(min64(chunkBytes, it.bufStart))
		data, ok, err := it.r.read(it.b, it.bufStart-int64(n), n)
		if err != nil {
			return line{}, false, err
		}
		if !ok {
			it.exhausted = true
			return line{}, false, nil
		}
		it.buf = append(data, it.buf...)
		it.bufStart -= int64(n)
	}
}

// Tail returns the newest page.
func (r *Reader) Tail(ctx context.Context) (Page, error) { return r.Before(ctx, "") }

// Before returns the page that ends where cursor starts. An empty cursor
// means the end of the file.
func (r *Reader) Before(ctx context.Context, cur string) (Page, error) {
	if r.db != nil {
		return r.dbBefore(ctx, cur)
	}
	if r.adb != nil {
		return r.antBefore(ctx, cur)
	}
	page := r.newPage()
	r.checkHead()
	size, err := r.src.Size()
	if err != nil {
		return page, ErrUnavailable
	}
	b := &budget{left: r.readBudget}
	it := &backIter{r: r, b: b}
	var consumed, startOff int64
	startSkip := false
	if cur == "" {
		last, found, exhausted, err := r.lastNewline(size, b)
		if err != nil {
			return page, err
		}
		if !found {
			page.StartReached = !exhausted
			page.Bounded = exhausted
			if !exhausted {
				page.Newer = encodeCursor(r.harness, r.id, cursor{})
			}
			r.applyHead(&page)
			return page, nil
		}
		it.bufStart, it.lineEnd = last, last
		consumed, startOff = last+1, last+1
		page.Newer = encodeCursor(r.harness, r.id, cursor{off: last + 1})
	} else {
		c, err := decodeCursor(r.harness, r.id, cur)
		if err != nil || c.off > size {
			return page, ErrCursor
		}
		startOff, startSkip, consumed = c.off, c.skip, c.off
		switch {
		case c.skip:
			it.discard, it.discardPos = true, c.off
		case c.off == 0:
			page.StartReached = true
			r.applyHead(&page)
			return page, nil
		default:
			prev, ok, err := r.read(b, c.off-1, 1)
			if err != nil {
				return page, err
			}
			if !ok || prev[0] != '\n' {
				return page, ErrCursor
			}
			it.bufStart, it.lineEnd = c.off-1, c.off-1
			page.Newer = encodeCursor(r.harness, r.id, cursor{off: c.off})
		}
	}

	limit := r.pageCap - pageEnvelopeReserve
	used := 0
	var rev []Turn
	capped := false
	for len(rev) < r.turnCap {
		if ctx.Err() != nil {
			return page, ErrUnavailable
		}
		ln, ok, err := it.next()
		if err != nil {
			return page, err
		}
		if !ok {
			break
		}
		if ln.oversize {
			page.Skipped++
			consumed = ln.start
			continue
		}
		raw, oc := r.ad.parse(ln.data)
		switch oc {
		case outIgnore:
			consumed = ln.start
			continue
		case outShape:
			page.Skipped++
			page.degrade(ReasonShape)
			consumed = ln.start
			continue
		case outVersion:
			page.degrade(ReasonVersion)
		}
		t := finalize(raw)
		sz := marshaledLen(t) + 1
		if len(rev) == 0 && sz > limit {
			t = fit(t, limit-1)
			sz = marshaledLen(t) + 1
		} else if used+sz > limit {
			capped = true
			break
		}
		rev = append(rev, t)
		used += sz
		consumed = ln.start
		page.Truncated = page.Truncated || t.Truncated
	}
	if len(rev) >= r.turnCap {
		capped = true
	}
	for i := len(rev) - 1; i >= 0; i-- {
		page.Turns = append(page.Turns, rev[i])
	}
	switch {
	case capped:
		if consumed > 0 {
			page.Older = encodeCursor(r.harness, r.id, cursor{off: consumed})
		} else {
			page.StartReached = true
		}
	case it.done:
		page.StartReached = true
	case it.exhausted:
		page.Bounded = true
		next := cursor{off: consumed}
		if it.discard {
			next = cursor{off: it.discardPos, skip: true}
		}
		// A cursor that did not move would loop forever; leave it empty and
		// let the Bounded flag say why.
		if (next.off != startOff || next.skip != startSkip) && next.off > 0 {
			page.Older = encodeCursor(r.harness, r.id, next)
		}
	}
	r.applyHead(&page)
	return page, nil
}

func (r *Reader) applyHead(p *Page) {
	if r.headBad {
		p.degrade(ReasonVersion)
	}
}

// After returns complete lines appended at or after cursor, oldest first. The
// cursor comes from Page.Newer or an earlier After page. A final line without
// its newline is left for a later call.
func (r *Reader) After(ctx context.Context, cur string) (Page, error) {
	if r.db != nil {
		return r.dbAfter(ctx, cur)
	}
	if r.adb != nil {
		return r.antAfter(ctx, cur)
	}
	page := r.newPage()
	r.checkHead()
	c, err := decodeCursor(r.harness, r.id, cur)
	if err != nil {
		return page, err
	}
	size, err := r.src.Size()
	if err != nil || c.off > size {
		return page, ErrCursor
	}
	b := &budget{left: r.readBudget}
	if !c.skip && c.off > 0 {
		prev, ok, err := r.read(b, c.off-1, 1)
		if err != nil {
			return page, err
		}
		if !ok || prev[0] != '\n' {
			return page, ErrCursor
		}
	}
	limit := r.pageCap - pageEnvelopeReserve
	used := 0
	full := false
	discard := c.skip
	consumed, pos := c.off, c.off
	lineStart := c.off
	var buf []byte
scan:
	for pos < size && !full {
		if ctx.Err() != nil {
			return page, ErrUnavailable
		}
		n := int(min64(chunkBytes, size-pos))
		data, ok, err := r.read(b, pos, n)
		if err != nil {
			return page, err
		}
		if !ok {
			page.Bounded = true
			break
		}
		base := pos
		pos += int64(n)
		if discard {
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				continue
			}
			page.Skipped++
			discard = false
			lineStart = base + int64(i) + 1
			consumed = lineStart
			data = data[i+1:]
		}
		buf = append(buf, data...)
		if len(buf) > r.bufHigh {
			r.bufHigh = len(buf)
		}
		for {
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				break
			}
			next := lineStart + int64(i) + 1
			var raw rawTurn
			oc := outIgnore
			if i > maxLineBytes {
				page.Skipped++
			} else {
				raw, oc = r.ad.parse(buf[:i])
			}
			switch oc {
			case outIgnore:
			case outShape:
				page.Skipped++
				page.degrade(ReasonShape)
			default:
				if oc == outVersion {
					page.degrade(ReasonVersion)
				}
				t := finalize(raw)
				sz := marshaledLen(t) + 1
				if len(page.Turns) == 0 && sz > limit {
					t = fit(t, limit-1)
					sz = marshaledLen(t) + 1
				} else if used+sz > limit {
					full = true
					break scan
				}
				page.Turns = append(page.Turns, t)
				used += sz
				page.Truncated = page.Truncated || t.Truncated
			}
			lineStart, consumed = next, next
			buf = buf[i+1:]
			if len(page.Turns) >= r.turnCap {
				full = true
				break scan
			}
		}
		if len(buf) > maxLineBytes {
			discard, buf = true, nil
		}
	}
	next := cursor{off: consumed}
	if discard {
		next = cursor{off: pos, skip: true}
	}
	page.Newer = encodeCursor(r.harness, r.id, next)
	page.More = full || page.Bounded
	r.applyHead(&page)
	return page, nil
}

// Summary builds the index entry from a bounded window at the tail. Turns is
// exact only when the whole file fit in the window.
func (r *Reader) Summary(ctx context.Context) (Index, error) {
	if r.db != nil {
		return r.dbSummary(ctx)
	}
	if r.adb != nil {
		return r.antSummary(ctx)
	}
	idx := Index{Harness: r.harness, SessionID: r.id, AdapterVersion: r.ad.tag}
	r.checkHead()
	size, err := r.src.Size()
	if err != nil {
		return idx, ErrUnavailable
	}
	idx.Bytes = size
	b := &budget{left: summaryReadBudget}
	last, found, exhausted, err := r.lastNewline(size, b)
	if err != nil {
		return idx, err
	}
	if !found {
		idx.TurnsExact = !exhausted
		return idx, nil
	}
	it := &backIter{r: r, b: b, bufStart: last, lineEnd: last}
	var newest *rawTurn
	for {
		if ctx.Err() != nil {
			return idx, ErrUnavailable
		}
		ln, ok, err := it.next()
		if err != nil {
			return idx, err
		}
		if !ok {
			break
		}
		if ln.oversize {
			continue
		}
		raw, oc := r.ad.parse(ln.data)
		switch oc {
		case outIgnore:
			continue
		case outShape:
			idx.Degraded, idx.DegradedWhy = true, ReasonShape
			continue
		case outVersion:
			idx.Degraded, idx.DegradedWhy = true, ReasonVersion
		}
		idx.Turns++
		if newest == nil {
			cp := raw
			newest = &cp
		}
	}
	idx.TurnsExact = it.done
	if r.headBad {
		idx.Degraded, idx.DegradedWhy = true, ReasonVersion
	}
	if newest != nil {
		t := finalize(*newest)
		idx.LastTurnAt = t.Time
		text := t.Text
		if text == "" {
			text = t.ToolSummary
		}
		idx.Digest = Digest(text)
	}
	return idx, nil
}
