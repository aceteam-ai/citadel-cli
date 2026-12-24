package sessiontranscript

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

// NewAntigravityReader binds an opened Antigravity conversation database to its
// conversation id. The returned Reader has the same surface and caps as the
// file readers; the cursor is a row position (creation time, then row id).
func NewAntigravityReader(id string, db *AntigravityDB) (*Reader, error) {
	if !antigravityConversationID.MatchString(id) || db == nil {
		return nil, ErrRefused
	}
	return &Reader{harness: "antigravity", id: id, adb: db, ad: antigravityAdapter, readBudget: defaultReadBudget, turnCap: MaxPageTurns, pageCap: MaxPageBytes}, nil
}

// antigravityCursorCheck binds a cursor to the harness, the conversation and
// the row position. The tag is distinct from the opencode cursor tags, so a
// cursor from another adapter is refused even if its fields parse.
func antigravityCursorCheck(id string, p antPos) string {
	sum := sha256.Sum256([]byte("sessiontranscript|a1|antigravity|" + id + "|" + strconv.FormatInt(p.t, 10) + "|" + p.id))
	return hex.EncodeToString(sum[:4])
}

func encodeAntigravityCursor(id string, p antPos) string {
	t, rid := formatAntPos(p)
	return "a1." + t + "." + rid + "." + antigravityCursorCheck(id, p)
}

func decodeAntigravityCursor(id, s string) (antPos, error) {
	parts := strings.Split(s, ".")
	if len(parts) != 4 || parts[0] != "a1" {
		return antPos{}, ErrCursor
	}
	t, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || t < 0 || strconv.FormatInt(t, 10) != parts[1] {
		return antPos{}, ErrCursor
	}
	p := antPos{t: t}
	if parts[2] != "~" {
		if !antigravityRowID.MatchString(parts[2]) {
			return antPos{}, ErrCursor
		}
		p.id = parts[2]
	}
	if antigravityCursorCheck(id, p) != parts[3] {
		return antPos{}, ErrCursor
	}
	return p, nil
}

func (r *Reader) encodeAntigravityCursor(p antPos) string {
	return encodeAntigravityCursor(r.id, p)
}

func (r *Reader) decodeAntigravityCursor(s string) (antPos, error) {
	return decodeAntigravityCursor(r.id, s)
}

// antItem is one message row after parsing.
type antItem struct {
	pos       antPos
	raw       rawTurn
	oc        outcome
	skipped   bool // the row was too large or malformed and was counted
	held      bool // the newest row, still being written
	partial   bool // parts beyond the read budget were left out
	carriable bool // pos can be written into a cursor
}

// antIter walks message rows of one conversation in one direction, one bounded
// batch at a time, inside a read transaction. Every query it issues is a keyset
// seek on the (conversation_id, time_created, id) index with a LIMIT.
type antIter struct {
	r       *Reader
	ctx     context.Context
	tx      *sql.Tx
	desc    bool
	pos     *antPos // exclusive bound for the next fetch
	batch   int
	buf     []antRow
	more    bool // rows exist beyond buf
	started bool
	fresh   bool // no bound at the start: the first row of a desc walk is the newest
	b       *budget
	scanned int
	yielded int
	limit   int // rows this call may look at
	done    bool
	bounded bool
	degrade string // set when a row did not match the mapped shape
	skipped int
}

func (it *antIter) next() (antItem, bool, error) {
	if it.done {
		return antItem{}, false, nil
	}
	if len(it.buf) == 0 {
		if it.started && !it.more {
			it.done = true
			return antItem{}, false, nil
		}
		if it.scanned >= it.limit || it.b.left <= 0 {
			it.done, it.bounded = true, true
			return antItem{}, false, nil
		}
		rows, err := it.r.adb.messages(it.ctx, it.tx, it.r.id, it.desc, it.pos, it.batch+1)
		if err != nil {
			return antItem{}, false, ErrUnavailable
		}
		first := !it.started
		it.started = true
		it.more = len(rows) > it.batch
		if it.more {
			rows = rows[:it.batch]
		}
		it.buf = rows
		if len(rows) == 0 {
			it.done = true
			return antItem{}, false, nil
		}
		it.fresh = first && it.pos == nil
	}
	if it.b.left <= 0 || it.scanned >= it.limit {
		it.done, it.bounded = true, true
		return antItem{}, false, nil
	}
	row := it.buf[0]
	it.buf = it.buf[1:]
	p := row.pos()
	it.pos = &p
	it.scanned++
	prior := it.yielded // rows this walk already returned
	it.yielded++
	first := it.fresh
	it.fresh = false
	// The newest row of the conversation: the first of a walk that began at
	// the top, or the last row of an ascending walk with nothing after it.
	newest := (it.desc && first) || (!it.desc && len(it.buf) == 0 && !it.more)

	item := antItem{pos: p, carriable: antigravityRowID.MatchString(row.id) && row.created >= 0}
	if row.data == nil {
		item.skipped, item.oc = true, outIgnore
		it.skipped++
		return item, true, nil
	}
	it.b.left -= int64(len(row.data))
	var msg opencodeMessage
	if json.Unmarshal(row.data, &msg) != nil || !antigravityRole(msg.Role) {
		item.skipped, item.oc = true, outShape
		it.skipped++
		it.degrade = ReasonShape
		return item, true, nil
	}
	parts, size, more, over, err := it.r.adb.parts(it.ctx, it.tx, row.id, it.b.left)
	if err != nil {
		return antItem{}, false, ErrUnavailable
	}
	if over && prior > 0 {
		// The rest of the read budget cannot hold this message. Stop before
		// it, so the next call starts at it.
		it.done, it.bounded = true, true
		return antItem{}, false, nil
	}
	if over {
		// The first row of a walk is always returned, with the parts that fit,
		// so the cursor always advances: a message larger than the whole budget
		// cannot stop paging in either direction.
		item.partial = true
	}
	it.b.left -= size
	if more {
		it.skipped++
	}
	if newest && antigravityHeld(msg, len(parts)) {
		item.held = true
		return item, true, nil
	}
	for i, raw := range parts {
		if raw == nil {
			// Over the per-part cap: counted, never decoded.
			it.skipped++
			parts[i] = []byte(`{}`)
		}
	}
	item.raw, item.oc = antigravityTurn(row, msg, parts)
	return item, true, nil
}

func (r *Reader) antDegradedPage(page *Page) bool {
	if r.adb.degraded == "" {
		return false
	}
	page.degrade(r.adb.degraded)
	page.StartReached = true
	return true
}

func (r *Reader) antVersion(page *Page) {
	if !r.ad.supported(r.adb.version) {
		page.degrade(ReasonVersion)
	}
}

func (r *Reader) antBegin(ctx context.Context) (*sql.Tx, error) {
	tx, err := r.adb.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, ErrUnavailable
	}
	return tx, nil
}

// antBefore returns the page that ends where cur starts, newest row first
// internally, oldest first in the page. An empty cursor starts at the newest
// row.
func (r *Reader) antBefore(ctx context.Context, cur string) (Page, error) {
	page := r.newPage()
	var bound *antPos
	if cur != "" {
		p, err := r.decodeAntigravityCursor(cur)
		if err != nil {
			return page, err
		}
		bound = &p
	}
	if r.antDegradedPage(&page) {
		return page, nil
	}
	r.antVersion(&page)
	tx, err := r.antBegin(ctx)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	b := &budget{left: r.readBudget}
	it := &antIter{r: r, ctx: ctx, tx: tx, desc: true, pos: bound, batch: r.turnCap, b: b, limit: maxAntigravityScan}
	limit := r.pageCap - pageEnvelopeReserve
	used := 0
	var rev []Turn
	var oldest, newest *antPos
	capped := false
	for len(rev) < r.turnCap {
		if ctx.Err() != nil {
			return page, ErrUnavailable
		}
		item, ok, err := it.next()
		if err != nil {
			return page, err
		}
		if !ok {
			break
		}
		if item.held {
			// The newest row is still being written. It is neither returned
			// nor covered by the cursors, so the next call returns it once.
			newest = nil
			continue
		}
		if item.oc == outShape && !item.skipped {
			page.Skipped++
			page.degrade(ReasonShape)
		}
		if item.partial {
			page.Truncated, page.Bounded = true, true
		}
		if item.oc == outTurn {
			t := finalize(item.raw)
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
			page.Truncated = page.Truncated || t.Truncated
		}
		if item.carriable {
			p := item.pos
			oldest = &p
			if newest == nil {
				newest = &p
			}
		}
	}
	page.Skipped += it.skipped
	if it.degrade != "" {
		page.degrade(it.degrade)
	}
	for i := len(rev) - 1; i >= 0; i-- {
		page.Turns = append(page.Turns, rev[i])
	}
	if len(rev) >= r.turnCap {
		capped = true
	}
	switch {
	case capped && oldest != nil:
		page.Older = r.encodeAntigravityCursor(*oldest)
	case it.bounded:
		page.Bounded = true
		// A cursor that did not move would loop forever; leave it empty and
		// let Bounded say why.
		if oldest != nil && (bound == nil || oldest.less(*bound)) {
			page.Older = r.encodeAntigravityCursor(*oldest)
		}
	default:
		page.StartReached = true
	}
	switch {
	case newest != nil:
		page.Newer = r.encodeAntigravityCursor(*newest)
	case bound != nil:
		page.Newer = r.encodeAntigravityCursor(*bound)
	default:
		page.Newer = r.encodeAntigravityCursor(r.adb.startPos())
	}
	return page, nil
}

// antAfter returns rows after cur, oldest first. A newest row that is still
// being written is left for a later call.
func (r *Reader) antAfter(ctx context.Context, cur string) (Page, error) {
	page := r.newPage()
	p, err := r.decodeAntigravityCursor(cur)
	if err != nil {
		return page, err
	}
	if r.antDegradedPage(&page) {
		page.StartReached = false
		page.Newer = cur
		return page, nil
	}
	r.antVersion(&page)
	tx, err := r.antBegin(ctx)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	b := &budget{left: r.readBudget}
	it := &antIter{r: r, ctx: ctx, tx: tx, pos: &p, batch: r.turnCap, b: b, limit: maxAntigravityScan}
	limit := r.pageCap - pageEnvelopeReserve
	used := 0
	last := p
	full := false
	for len(page.Turns) < r.turnCap {
		if ctx.Err() != nil {
			return page, ErrUnavailable
		}
		item, ok, err := it.next()
		if err != nil {
			return page, err
		}
		if !ok {
			break
		}
		if item.held {
			break
		}
		if item.oc == outShape && !item.skipped {
			page.Skipped++
			page.degrade(ReasonShape)
		}
		if item.partial {
			page.Truncated, page.Bounded = true, true
		}
		if item.oc == outTurn {
			t := finalize(item.raw)
			sz := marshaledLen(t) + 1
			if len(page.Turns) == 0 && sz > limit {
				t = fit(t, limit-1)
				sz = marshaledLen(t) + 1
			} else if used+sz > limit {
				full = true
				break
			}
			page.Turns = append(page.Turns, t)
			used += sz
			page.Truncated = page.Truncated || t.Truncated
		}
		if item.carriable {
			last = item.pos
		}
	}
	if len(page.Turns) >= r.turnCap {
		full = true
	}
	page.Skipped += it.skipped
	if it.degrade != "" {
		page.degrade(it.degrade)
	}
	page.Bounded = page.Bounded || it.bounded
	page.Newer = r.encodeAntigravityCursor(last)
	page.More = full || page.Bounded
	return page, nil
}

// antSummary builds the index entry from the newest rows. Turns is exact only
// when the whole conversation fit in the window. Bytes counts the JSON read.
func (r *Reader) antSummary(ctx context.Context) (Index, error) {
	idx := Index{Harness: r.harness, SessionID: r.id, AdapterVersion: r.ad.tag}
	if r.adb.degraded != "" {
		idx.Degraded, idx.DegradedWhy = true, r.adb.degraded
		return idx, nil
	}
	if !r.ad.supported(r.adb.version) {
		idx.Degraded, idx.DegradedWhy = true, ReasonVersion
	}
	tx, err := r.antBegin(ctx)
	if err != nil {
		return idx, err
	}
	defer tx.Rollback()
	b := &budget{left: summaryReadBudget}
	it := &antIter{r: r, ctx: ctx, tx: tx, desc: true, batch: 50, b: b, limit: maxAntigravitySummaryRows}
	var newest *rawTurn
	for {
		if ctx.Err() != nil {
			return idx, ErrUnavailable
		}
		item, ok, err := it.next()
		if err != nil {
			return idx, err
		}
		if !ok {
			break
		}
		if item.held || item.skipped {
			continue
		}
		switch item.oc {
		case outShape:
			idx.Degraded, idx.DegradedWhy = true, ReasonShape
			continue
		case outTurn:
			idx.Turns++
			if newest == nil {
				cp := item.raw
				newest = &cp
			}
		}
	}
	idx.Bytes = summaryReadBudget - b.left
	idx.TurnsExact = !it.bounded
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
