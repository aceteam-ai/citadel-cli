package sessiontranscript

import (
	"encoding/json"
	"time"
)

// opencodeAdapterV2 reads the 2.x table layout. The mapping follows the
// opencode source at release v2.4.5 (commit
// 891bb1ba27226896e237752663fa4d9e5067ed1d, repository sst/opencode, which now
// redirects to anomalyco/opencode):
//
//   - packages/core/src/session/sql.ts: tables `session_v2`, `session_message`
//     and `session_part`. `session_message(id, session_id, type, seq,
//     time_created, time_updated, data)` has the unique index
//     `session_message_session_seq_idx (session_id, seq)` and
//     `session_message_session_type_seq_idx (session_id, type, seq)`;
//     `session_part(message_id, session_id, ordinal, type, call_id,
//     time_created, time_updated, data)` has the primary key (message_id,
//     ordinal). `data` omits `id` and `type`, which are columns. The DDL is in
//     the migrations 20260804233008_loose_psylocke, 20260603160727 and
//     20261029002625_session_part under packages/core/src/database/migration.
//   - packages/schema/src/session-message.ts: the message shapes. A `user`
//     message carries `text`; an `assistant` message carries `content`, a list
//     of `text`, `reasoning` and `tool` parts, plus `time.completed` and
//     `error`. A tool part has `name` and `state` (`status` streaming,
//     running, completed or error; `input`; completed `content` items of type
//     text or file; error `error.message`).
//   - packages/core/src/session/projector.ts and history.ts: the projector
//     writes each assistant part as a `session_part` row and leaves `content`
//     empty in the message row. A row an older build wrote inline keeps its
//     `data.content`, and a row with both reads as the part rows followed by
//     the inline content. Both are read here.
//   - packages/core/src/session/message-updater.ts: a new step marks the
//     previous assistant message completed, and the idle marker settles it, so
//     an unfinished assistant message is only still being written while no
//     user, assistant or idle row follows it.
//
// The message `seq` is the order opencode replays a session in. It is unique
// per session and strictly increasing for new rows (a fork reserves the parent's
// sequence), so it is the cursor: no tiebreak is needed because no two rows of
// a session share a seq, and the schema check requires that unique index.
//
// Only `user` messages and `text` and `tool` parts of `assistant` messages
// become turns. `reasoning` parts are never selected, and every other message
// type (agent, model and location switches, system, synthetic and skill
// notices, shell runs, compactions, idle markers) is skipped without its data
// being read. Provider `native` replay data, `metadata`, file attachments and
// tool `metadata` are never read into a turn. The session version recorded on a
// row is the release that created it, which is not the layout (a migrated 1.x
// session lives in the 2.x tables), so the 1.x and 2.x majors are both
// accepted. No real opencode database was read; fixtures are synthetic
// databases built from that DDL.
var opencodeAdapterV2 = &adapter{
	harness:   "opencode",
	tag:       "opencode/2",
	tested:    "2.4.5",
	supported: func(v string) bool { m := majorVersion(v); return m == 1 || m == 2 },
}

// opencodeSchemaSourceV2 names the release the 2.x mapping follows. Fixtures
// under testdata/opencode record the same value.
const opencodeSchemaSourceV2 = "opencode v2.4.5 891bb1ba27226896e237752663fa4d9e5067ed1d"

// opencodeAdapterFor returns the adapter for the layout the session was
// found in. A database that is degraded has no layout and reports the 1.x tag.
func opencodeAdapterFor(db *OpencodeDB) *adapter {
	if db != nil && db.layout == ocLayoutV2 {
		return opencodeAdapterV2
	}
	return opencodeAdapter
}

// opencodeV2Kind reports whether a 2.x message type can become a turn.
func opencodeV2Kind(kind string) bool { return kind == "user" || kind == "assistant" }

// opencodeV2Message is the part of a message row's data a turn needs.
type opencodeV2Message struct {
	Text    *string           `json:"text"`
	Content []json.RawMessage `json:"content"`
	Time    *struct {
		Completed json.RawMessage `json:"completed"`
	} `json:"time"`
	Error json.RawMessage `json:"error"`
}

func (m *opencodeV2Message) completed() bool {
	return m.Time != nil && present(m.Time.Completed)
}

type opencodeV2Part struct {
	Type  string  `json:"type"`
	Text  *string `json:"text"`
	Name  string  `json:"name"`
	State *struct {
		Status  string          `json:"status"`
		Input   json.RawMessage `json:"input"`
		Content []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		} `json:"content"`
		Error *struct {
			Message *string `json:"message"`
		} `json:"error"`
	} `json:"state"`
}

// opencodeV2Unfinished reports whether an assistant message has neither a
// completion time nor an error. The caller decides whether anything newer
// settles it.
func opencodeV2Unfinished(kind string, m opencodeV2Message) bool {
	return kind == "assistant" && !m.completed() && !present(m.Error)
}

// opencodeV2Turn maps one message. parts are the `session_part` rows in
// ordinal order as raw JSON; the message's own inline content follows them. A
// part that does not decode is a shape failure.
func opencodeV2Turn(row ocRow, msg opencodeV2Message, parts [][]byte) (rawTurn, outcome) {
	r := rawTurn{messageID: row.id, role: row.kind}
	if row.created > 0 {
		r.at = time.UnixMilli(row.created).UTC().Format(time.RFC3339Nano)
	}
	if row.kind == "user" {
		if msg.Text == nil || *msg.Text == "" {
			return rawTurn{}, outIgnore
		}
		r.text = *msg.Text
		return r, outTurn
	}
	var texts []string
	all := make([][]byte, 0, len(parts)+len(msg.Content))
	all = append(all, parts...)
	for _, raw := range msg.Content {
		all = append(all, raw)
	}
	for _, raw := range all {
		var p opencodeV2Part
		if json.Unmarshal(raw, &p) != nil {
			return rawTurn{}, outShape
		}
		switch p.Type {
		case "text":
			if p.Text == nil || *p.Text == "" {
				continue
			}
			texts = append(texts, *p.Text)
		case "tool":
			name := p.Name
			if name == "" {
				name = "tool"
			}
			input := json.RawMessage(`{}`)
			if p.State != nil && p.State.Status != "streaming" && present(p.State.Input) {
				// While a call streams, its input is a partial string.
				input = p.State.Input
			}
			r.calls = append(r.calls, callText(name, input))
			if p.State == nil {
				continue
			}
			switch p.State.Status {
			case "completed":
				var out []string
				for _, c := range p.State.Content {
					// File content is a reference, never read.
					if c.Type == "text" && c.Text != nil && *c.Text != "" {
						out = append(out, *c.Text)
					}
				}
				if len(out) > 0 {
					r.results = append(r.results, toolText(joinNonEmpty(out)))
				}
			case "error":
				// The error's message only: its provider response body, status
				// and metadata are not read.
				if p.State.Error != nil && p.State.Error.Message != nil {
					r.results = append(r.results, toolText(*p.State.Error.Message))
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
