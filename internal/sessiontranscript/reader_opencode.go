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

// NewDBReader binds an opened opencode database to one session. The returned
// Reader has the same surface and caps as a file Reader; the cursor is a row
// position (creation time, then row id) instead of a byte offset.
func NewDBReader(id string, db *OpencodeDB) (*Reader, error) {
	if !opencodeSessionID.MatchString(id) || db == nil {
		return nil, ErrRefused
	}
	return &Reader{harness: "opencode", id: id, db: db, ad: opencodeAdapterFor(db), readBudget: defaultReadBudget, turnCap: MaxPageTurns, pageCap: MaxPageBytes}, nil
}

// rowCursorCheck binds a cursor to the harness, the session and the layout.
// The 1.x form is unchanged; the 2.x form carries its own tag, so a cursor from
// one layout is refused by the other.
func rowCursorCheck(harness, id string, p ocPos) string {
	return rowCursorCheckFor(ocLayoutV1, harness, id, p)
}

func rowCursorCheckFor(l ocLayout, harness, id string, p ocPos) string {
	tag := "sessiontranscript|2|"
	if l == ocLayoutV2 {
		tag = "sessiontranscript|2v2|"
	}
	sum := sha256.Sum256([]byte(tag + harness + "|" + id + "|" + strconv.FormatInt(p.t, 10) + "|" + p.id))
	return hex.EncodeToString(sum[:4])
}

func encodeRowCursor(harness, id string, p ocPos) string {
	return encodeRowCursorFor(ocLayoutV1, harness, id, p)
}

func encodeRowCursorFor(l ocLayout, harness, id string, p ocPos) string {
	t, rid := formatPos(p)
	prefix := "o1."
	if l == ocLayoutV2 {
		prefix = "o2."
	}
	return prefix + t + "." + rid + "." + rowCursorCheckFor(l, harness, id, p)
}

func decodeRowCursor(harness, id, s string) (ocPos, error) {
	return decodeRowCursorFor(ocLayoutV1, harness, id, s)
}

func decodeRowCursorFor(l ocLayout, harness, id, s string) (ocPos, error) {
	parts := strings.Split(s, ".")
	prefix, min := "o1", int64(0)
	if l == ocLayoutV2 {
		// A 2.x session's first row may have seq 0, so the start of a session
		// is -1.
		prefix, min = "o2", -1
	}
	if len(parts) != 4 || parts[0] != prefix {
		return ocPos{}, ErrCursor
	}
	t, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || t < min || strconv.FormatInt(t, 10) != parts[1] {
		return ocPos{}, ErrCursor
	}
	p := ocPos{t: t}
	if parts[2] != "~" {
		// A 2.x position is the seq alone: no row id rides in the cursor.
		if l == ocLayoutV2 || !opencodeRowID.MatchString(parts[2]) {
			return ocPos{}, ErrCursor
		}
		p.id = parts[2]
	}
	if rowCursorCheckFor(l, harness, id, p) != parts[3] {
		return ocPos{}, ErrCursor
	}
	return p, nil
}

func (r *Reader) encodeCursor(p ocPos) string {
	return encodeRowCursorFor(r.db.layout, r.harness, r.id, p)
}

func (r *Reader) decodeCursor(s string) (ocPos, error) {
	return decodeRowCursorFor(r.db.layout, r.harness, r.id, s)
}

// ocItem is one message row after parsing.
type ocItem struct {
	pos       ocPos
	raw       rawTurn
	oc        outcome
	skipped   bool // the row was too large or malformed and was counted
	held      bool // the newest row, still being written
	partial   bool // parts beyond the read budget were left out
	carriable bool // pos can be written into a cursor
}

// ocIter walks message rows of one session in one direction, one bounded
// batch at a time, inside a read transaction. Every query it issues is a
// keyset seek on the (session_id, time_created, id) index with a LIMIT.
type ocIter struct {
	r       *Reader
	ctx     context.Context
	tx      *sql.Tx
	desc    bool
	pos     *ocPos // exclusive bound for the next fetch
	batch   int
	buf     []ocRow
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

func (it *ocIter) next() (ocItem, bool, error) {
	if it.done {
		return ocItem{}, false, nil
	}
	if len(it.buf) == 0 {
		if it.started && !it.more {
			it.done = true
			return ocItem{}, false, nil
		}
		if it.scanned >= it.limit || it.b.left <= 0 {
			it.done, it.bounded = true, true
			return ocItem{}, false, nil
		}
		rows, err := it.r.db.messages(it.ctx, it.tx, it.r.id, it.desc, it.pos, it.batch+1)
		if err != nil {
			return ocItem{}, false, ErrUnavailable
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
			return ocItem{}, false, nil
		}
		it.fresh = first && it.pos == nil
	}
	if it.b.left <= 0 || it.scanned >= it.limit {
		it.done, it.bounded = true, true
		return ocItem{}, false, nil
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
	// The newest row of the session: the first of a walk that began at the
	// top, or the last row of an ascending walk with nothing after it.
	newest := (it.desc && first) || (!it.desc && len(it.buf) == 0 && !it.more)

	if it.r.db.layout == ocLayoutV2 {
		return it.nextV2(row, ocItem{pos: p, carriable: p.t >= 0}, prior)
	}
	item := ocItem{pos: p, carriable: opencodeRowID.MatchString(row.id) && row.created >= 0}
	if row.data == nil {
		item.skipped, item.oc = true, outIgnore
		it.skipped++
		return item, true, nil
	}
	it.b.left -= int64(len(row.data))
	var msg opencodeMessage
	if json.Unmarshal(row.data, &msg) != nil || !opencodeRole(msg.Role) {
		item.skipped, item.oc = true, outShape
		it.skipped++
		it.degrade = ReasonShape
		return item, true, nil
	}
	parts, size, more, over, err := it.r.db.parts(it.ctx, it.tx, row.id, it.b.left)
	if err != nil {
		return ocItem{}, false, ErrUnavailable
	}
	if over && prior > 0 {
		// The rest of the read budget cannot hold this message. Stop before
		// it, so the next call starts at it.
		it.done, it.bounded = true, true
		return ocItem{}, false, nil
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
	if newest && opencodeHeld(msg, len(parts)) {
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
	item.raw, item.oc = opencodeTurn(row, msg, parts)
	return item, true, nil
}

// nextV2 maps one 2.x message row. A user message is its own row; an assistant
// message reads its part rows. prior is the number of rows this walk already
// returned.
func (it *ocIter) nextV2(row ocRow, item ocItem, prior int) (ocItem, bool, error) {
	if !opencodeV2Kind(row.kind) {
		// Not conversation: its data was never selected, and it is not a skip.
		item.oc = outIgnore
		return item, true, nil
	}
	if row.data == nil {
		item.skipped, item.oc = true, outIgnore
		it.skipped++
		return item, true, nil
	}
	it.b.left -= int64(len(row.data))
	var msg opencodeV2Message
	if json.Unmarshal(row.data, &msg) != nil {
		item.skipped, item.oc = true, outShape
		it.skipped++
		it.degrade = ReasonShape
		return item, true, nil
	}
	if row.kind == "user" {
		item.raw, item.oc = opencodeV2Turn(row, msg, nil)
		return item, true, nil
	}
	if opencodeV2Unfinished(row.kind, msg) {
		// Still being written unless a later row settles it. Rows that never
		// settle a message (a shell run, a notice) may follow it.
		later, err := it.r.db.laterTurn(it.ctx, it.tx, it.r.id, row.at.t)
		if err != nil {
			return ocItem{}, false, ErrUnavailable
		}
		if !later {
			item.held = true
			return item, true, nil
		}
	}
	parts, size, more, over, err := it.r.db.parts(it.ctx, it.tx, row.id, it.b.left)
	if err != nil {
		return ocItem{}, false, ErrUnavailable
	}
	if over && prior > 0 {
		it.done, it.bounded = true, true
		return ocItem{}, false, nil
	}
	if over {
		item.partial = true
	}
	it.b.left -= size
	if more {
		it.skipped++
	}
	if len(msg.Content) > maxOpencodeParts {
		msg.Content = msg.Content[:maxOpencodeParts]
		it.skipped++
	}
	for i, raw := range parts {
		if raw == nil {
			it.skipped++
			parts[i] = []byte(`{}`)
		}
	}
	item.raw, item.oc = opencodeV2Turn(row, msg, parts)
	return item, true, nil
}

func (r *Reader) dbDegradedPage(page *Page) bool {
	if r.db.degraded == "" {
		return false
	}
	page.degrade(r.db.degraded)
	page.StartReached = true
	return true
}

func (r *Reader) dbVersion(page *Page) {
	if !r.ad.supported(r.db.version) {
		page.degrade(ReasonVersion)
	}
}

func (r *Reader) dbBegin(ctx context.Context) (*sql.Tx, error) {
	tx, err := r.db.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, ErrUnavailable
	}
	return tx, nil
}

// dbBefore returns the page that ends where cur starts, newest row first
// internally, oldest first in the page. An empty cursor starts at the newest
// row.
func (r *Reader) dbBefore(ctx context.Context, cur string) (Page, error) {
	page := r.newPage()
	var bound *ocPos
	if cur != "" {
		p, err := r.decodeCursor(cur)
		if err != nil {
			return page, err
		}
		bound = &p
	}
	if r.dbDegradedPage(&page) {
		return page, nil
	}
	r.dbVersion(&page)
	tx, err := r.dbBegin(ctx)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	b := &budget{left: r.readBudget}
	it := &ocIter{r: r, ctx: ctx, tx: tx, desc: true, pos: bound, batch: r.turnCap, b: b, limit: maxOpencodeScan}
	limit := r.pageCap - pageEnvelopeReserve
	used := 0
	var rev []Turn
	var oldest, newest *ocPos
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
			// Rows above it (a 2.x shell run or notice) hold no turn, but
			// must not carry the forward cursor past it.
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
		page.Older = r.encodeCursor(*oldest)
	case it.bounded:
		page.Bounded = true
		// A cursor that did not move would loop forever; leave it empty and
		// let Bounded say why.
		if oldest != nil && (bound == nil || oldest.less(*bound)) {
			page.Older = r.encodeCursor(*oldest)
		}
	default:
		page.StartReached = true
	}
	switch {
	case newest != nil:
		page.Newer = r.encodeCursor(*newest)
	case bound != nil:
		page.Newer = r.encodeCursor(*bound)
	default:
		page.Newer = r.encodeCursor(r.db.startPos())
	}
	return page, nil
}

// dbAfter returns rows after cur, oldest first. A newest row that is still
// being written is left for a later call.
func (r *Reader) dbAfter(ctx context.Context, cur string) (Page, error) {
	page := r.newPage()
	p, err := r.decodeCursor(cur)
	if err != nil {
		return page, err
	}
	if r.dbDegradedPage(&page) {
		page.StartReached = false
		page.Newer = cur
		return page, nil
	}
	r.dbVersion(&page)
	tx, err := r.dbBegin(ctx)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	b := &budget{left: r.readBudget}
	it := &ocIter{r: r, ctx: ctx, tx: tx, pos: &p, batch: r.turnCap, b: b, limit: maxOpencodeScan}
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
	page.Newer = r.encodeCursor(last)
	page.More = full || page.Bounded
	return page, nil
}

// dbSummary builds the index entry from the newest rows. Turns is exact only
// when the whole session fit in the window. Bytes counts the JSON read.
func (r *Reader) dbSummary(ctx context.Context) (Index, error) {
	idx := Index{Harness: r.harness, SessionID: r.id, AdapterVersion: r.ad.tag}
	if r.db.degraded != "" {
		idx.Degraded, idx.DegradedWhy = true, r.db.degraded
		return idx, nil
	}
	if !r.ad.supported(r.db.version) {
		idx.Degraded, idx.DegradedWhy = true, ReasonVersion
	}
	tx, err := r.dbBegin(ctx)
	if err != nil {
		return idx, err
	}
	defer tx.Rollback()
	b := &budget{left: summaryReadBudget}
	it := &ocIter{r: r, ctx: ctx, tx: tx, desc: true, batch: 50, b: b, limit: maxSummaryRows}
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
