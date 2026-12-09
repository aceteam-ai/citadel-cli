package sessiontranscript

import (
	"bytes"
	"encoding/json"
	"regexp"
	"time"
)

// opencode keeps every session in one SQLite database, so it does not fit the
// line oriented adapter: there is no byte offset to tail. The mapping below
// follows the opencode source at release v1.19.6 (commit
// f4e363c8295fa90a03dddc451882fffe8fbce357):
//
//   - packages/core/src/session/sql.ts: tables `session`, `message` and `part`.
//     `message(id, session_id, time_created, time_updated, data)` and
//     `part(id, message_id, session_id, time_created, time_updated, data)` hold
//     JSON in `data` that omits the id columns. The indexes
//     `message_session_time_created_id_idx (session_id, time_created, id)` and
//     `part_message_id_id_idx (message_id, id)` come from the migration
//     20260312043431_session_message_cursor.
//   - packages/schema/src/v1/session.ts: `role` of a message, and the part
//     shapes `text`, `reasoning` and `tool` (state.status, input, output, error).
//
// The same release also defines `session_message` (an event projection used by
// the newer session model). It is not read by this adapter; the 2.x layout
// (`session_v2`, `session_message`, `session_part`) has its own adapter in
// adapter_opencode_v2.go, and OpencodeDB.probe chooses between the two per
// session. A database with neither layout is reported as degraded, never
// guessed at. No real opencode database was read; fixtures are synthetic
// databases built from that DDL.
//
// Only `text` parts (not synthetic or ignored) and `tool` parts become turns.
// `reasoning` parts are never read into a turn, and every other part type
// (files, patches, snapshots, step markers, retries, subtasks, compaction) is
// skipped. Session credentials live in other files (auth.json) and are never
// opened.
var opencodeAdapter = &adapter{
	harness:   "opencode",
	tag:       "opencode/1",
	tested:    "1.19.6",
	supported: func(v string) bool { return majorVersion(v) == 1 },
}

// opencodeSchemaSource names the release the mapping follows. Fixtures under
// testdata/opencode record the same value.
const opencodeSchemaSource = "opencode v1.19.6 f4e363c8295fa90a03dddc451882fffe8fbce357"

// opencodeDBRel is the one database path the reader opens, below the owner's
// home. It is opencode's default data directory (xdg-basedir data home) plus
// the default database name. Channel databases (opencode-<channel>.db), an
// OPENCODE_DB override and an XDG_DATA_HOME override are not found, and the
// read fails closed.
const opencodeDBRel = ".local/share/opencode/opencode.db"

// opencodeSessionID is opencode's SessionID: "ses_" and a 26 character
// identifier. The identifier is mixed case, so the id is never lowercased.
var opencodeSessionID = regexp.MustCompile(`^ses_[0-9A-Za-z]{16,40}$`)

// opencodeRowID bounds what a row id may look like to be carried in a cursor.
var opencodeRowID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

const (
	maxOpencodeMessageBytes = 64 << 10 // a message row's JSON; the content is in parts
	maxOpencodePartBytes    = maxLineBytes
	maxOpencodeParts        = 256
	maxOpencodeScan         = 2000 // message rows one call may look at
	maxSummaryRows          = 500
	maxOpencodeBusyTries    = 4
)

type opencodeMessage struct {
	Role string `json:"role"`
	Time *struct {
		Completed json.RawMessage `json:"completed"`
	} `json:"time"`
	Error json.RawMessage `json:"error"`
}

func present(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && string(t) != "null"
}

func (m *opencodeMessage) completed() bool {
	return m.Time != nil && present(m.Time.Completed)
}

type opencodePart struct {
	Type      string          `json:"type"`
	Text      *string         `json:"text"`
	Synthetic json.RawMessage `json:"synthetic"`
	Ignored   json.RawMessage `json:"ignored"`
	Tool      string          `json:"tool"`
	State     *struct {
		Status string          `json:"status"`
		Input  json.RawMessage `json:"input"`
		Output json.RawMessage `json:"output"`
		Error  json.RawMessage `json:"error"`
	} `json:"state"`
}

func isTrue(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "true" }

// opencodeHeld reports whether a message is still being written. A message that
// is the newest of its session and has no parts yet, or an assistant message
// with neither a completion time nor an error, is not returned and is not
// passed by a cursor: the next call returns it once. This is the row analogue
// of a final line that has no newline yet. Once a newer message exists, the
// older one is final whatever it holds.
func opencodeHeld(m opencodeMessage, parts int) bool {
	if parts == 0 {
		return true
	}
	return m.Role == "assistant" && !m.completed() && !present(m.Error)
}

// opencodeTurn maps one message and its parts. parts are the part rows in id
// order, as raw JSON; a part that does not decode is a shape failure.
func opencodeTurn(row ocRow, msg opencodeMessage, parts [][]byte) (rawTurn, outcome) {
	r := rawTurn{messageID: row.id, role: msg.Role}
	if row.created > 0 {
		r.at = time.UnixMilli(row.created).UTC().Format(time.RFC3339Nano)
	}
	var texts []string
	for _, raw := range parts {
		var p opencodePart
		if json.Unmarshal(raw, &p) != nil {
			return rawTurn{}, outShape
		}
		switch p.Type {
		case "text":
			if p.Text == nil || *p.Text == "" || isTrue(p.Synthetic) || isTrue(p.Ignored) {
				continue
			}
			texts = append(texts, *p.Text)
		case "tool":
			name := p.Tool
			if name == "" {
				name = "tool"
			}
			var input json.RawMessage
			if p.State != nil {
				input = p.State.Input
			}
			if !present(input) {
				input = json.RawMessage(`{}`)
			}
			r.calls = append(r.calls, callText(name, input))
			if p.State == nil {
				continue
			}
			switch p.State.Status {
			case "completed":
				var out string
				if json.Unmarshal(p.State.Output, &out) == nil {
					r.results = append(r.results, toolText(out))
				}
			case "error":
				var msg string
				if json.Unmarshal(p.State.Error, &msg) == nil {
					r.results = append(r.results, toolText(msg))
				}
			}
		}
		// Reasoning and every other part type are skipped on purpose.
	}
	r.text = joinNonEmpty(texts)
	if r.text == "" && len(r.calls) == 0 && len(r.results) == 0 {
		return rawTurn{}, outIgnore
	}
	return r, outTurn
}

func opencodeRole(role string) bool { return role == "user" || role == "assistant" }
