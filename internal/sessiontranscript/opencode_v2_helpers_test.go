//go:build linux || darwin

package sessiontranscript

import (
	"encoding/json"
	"fmt"
	"testing"
)

// oc2 is a synthetic opencode 2.x database. The fixture rows follow what the
// projector writes at v2.4.5: `id` and `type` are columns and not in data, an
// assistant message keeps `content` empty and its parts are session_part rows.
type oc2 struct{ *ocFix }

func newOc2(t *testing.T) *oc2 {
	t.Helper()
	f := &oc2{newOcFixWith(t, "schema_v2.sql")}
	f.exec("INSERT INTO project (id, worktree, time_created, time_updated) VALUES ('prj', '/work', 1, 1)")
	f.session2(ocSession, "2.4.5")
	return f
}

func (f *oc2) session2(id, version string) {
	f.t.Helper()
	f.exec("INSERT INTO session_v2 (id, project_id, slug, directory, title, version, time_created, time_updated) VALUES (?, 'prj', 's', '/work', 't', ?, 1, 1)", id, version)
}

func oc2ID(ord int) string { return fmt.Sprintf("msg_%08d", ord) }

// msg inserts a message row at seq with the given type and data.
func (f *oc2) msg(id string, seq int64, typ string, created int64, data string) {
	f.t.Helper()
	f.exec("INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?, ?)",
		id, ocSession, typ, seq, created, created, data)
}

// part inserts a session_part row. Its type column is read from the JSON.
func (f *oc2) part(msg string, ordinal int, data string) {
	f.t.Helper()
	var p struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		f.t.Fatalf("part %q: %v", data, err)
	}
	f.exec("INSERT INTO session_part (message_id, session_id, ordinal, type, call_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, NULL, 1, 1, ?)",
		msg, ocSession, ordinal, p.Type, data)
}

func oc2User(created int64, text string) string {
	return `{"time":{"created":` + fmt.Sprint(created) + `},"text":` + ocQuote(text) + `,"files":[]}`
}

func oc2Assistant(created int64, completed bool) string {
	if completed {
		return `{"agent":"build","model":{"id":"m","providerID":"p"},"content":[],"time":{"created":` + fmt.Sprint(created) + `,"completed":` + fmt.Sprint(created+1) + `},"finish":"stop"}`
	}
	return `{"agent":"build","model":{"id":"m","providerID":"p"},"content":[],"time":{"created":` + fmt.Sprint(created) + `}}`
}

func oc2Text(text string) string { return `{"type":"text","text":` + ocQuote(text) + `}` }

// turn inserts a finished message. ord is both the seq and the id.
func (f *oc2) turn(ord int, created int64, role, text string) string {
	f.t.Helper()
	id := oc2ID(ord)
	if role == "user" {
		f.msg(id, int64(ord), "user", created, oc2User(created, text))
		return id
	}
	f.msg(id, int64(ord), "assistant", created, oc2Assistant(created, true))
	f.part(id, 0, oc2Text(text))
	return id
}

func (f *oc2) reader() *Reader {
	f.t.Helper()
	return f.ocFix.reader()
}
