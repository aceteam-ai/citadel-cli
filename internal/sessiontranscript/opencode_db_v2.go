package sessiontranscript

import (
	"context"
	"database/sql"
	"errors"
)

// maxOpencodeV2MessageBytes caps a 2.x message row. The row holds the user's
// prompt text itself, and a row written by an older build can hold an
// assistant message's content inline, so it is as large as one JSON line of
// another harness may be.
const maxOpencodeV2MessageBytes = maxLineBytes

// messageQueryV2 is the one 2.x message query, a keyset seek on the unique
// (session_id, seq) index. Its parameters are the row size cap, the session,
// the bound's seq when bounded, and the limit. Only user and assistant rows
// ever return their data: every other message type (agent and model switches,
// system and skill notices, shell runs, compactions, idle markers) is a
// column value that never leaves SQLite as content.
func messageQueryV2(desc, bounded bool) string {
	q := `SELECT id, seq, time_created, type, octet_length(data), CASE WHEN type IN ('user','assistant') AND octet_length(data) <= ? THEN data END FROM session_message WHERE session_id = ?`
	op, order := ">", " ORDER BY seq ASC"
	if desc {
		op, order = "<", " ORDER BY seq DESC"
	}
	if bounded {
		q += " AND seq " + op + " ?"
	}
	return q + order + " LIMIT ?"
}

// partsQueryV2 reads one message's parts on the (message_id, ordinal) primary
// key. Only text and tool parts are selected, so a reasoning part's data is
// never read. Its parameters are the part size cap, the message and the limit.
const partsQueryV2 = `SELECT octet_length(data), CASE WHEN octet_length(data) <= ? THEN data END FROM session_part WHERE message_id = ? AND type IN ('text','tool') ORDER BY ordinal LIMIT ?`

// laterTurnQueryV2 asks whether a row that settles an unfinished assistant
// message follows seq: another user or assistant message (a new step marks the
// previous assistant completed), or the idle marker that ends the turn. It
// runs on the (session_id, type, seq) index.
const laterTurnQueryV2 = `SELECT 1 FROM session_message WHERE session_id = ? AND type IN ('user','assistant','idle') AND seq > ? LIMIT 1`

func (d *OpencodeDB) messagesV2(ctx context.Context, tx *sql.Tx, session string, desc bool, pos *ocPos, limit int) ([]ocRow, error) {
	q := messageQueryV2(desc, pos != nil)
	args := []any{int64(maxOpencodeV2MessageBytes), session}
	if pos != nil {
		args = append(args, pos.t)
	}
	args = append(args, limit)
	var out []ocRow
	err := d.retry(ctx, func() error {
		out = out[:0]
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ocRow
			var seq int64
			var data sql.NullString
			if err := rows.Scan(&r.id, &seq, &r.created, &r.kind, &r.size, &data); err != nil {
				return err
			}
			if data.Valid {
				r.data = []byte(data.String)
			}
			r.at = ocPos{t: seq}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// laterTurn reports whether a user, assistant or idle row follows seq.
func (d *OpencodeDB) laterTurn(ctx context.Context, tx *sql.Tx, session string, seq int64) (bool, error) {
	var found bool
	err := d.retry(ctx, func() error {
		var one int
		err := tx.QueryRowContext(ctx, laterTurnQueryV2, session, seq).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			found = false
			return nil
		}
		found = err == nil
		return err
	})
	return found, err
}
