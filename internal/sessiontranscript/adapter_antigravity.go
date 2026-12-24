package sessiontranscript

import (
	"regexp"
)

// Antigravity keeps one SQLite database per conversation at
// <state dir>/conversations/<conversation id>.db. The database is opened read
// only and paged by a row cursor, exactly as the opencode database is. The
// sibling files in the state directory (the OAuth token, conversation
// artifacts and the history file) are never named by the allowlist and are
// never opened.
//
// The mapping below is synthetic: no real Antigravity database was read. It
// follows the same conversation shapes the other SQLite adapter uses, so the
// bounds, redaction and degraded behaviour are shared:
//
//   - `conversation(id, version, ...)` records the release that wrote the file.
//   - `message(id, conversation_id, time_created, data)` holds message JSON.
//   - `part(id, message_id, data)` holds the message's content JSON.
//
// `text` parts are turn text and `tool` parts are calls with a completed
// result or an error. `reasoning` parts, file attachments and every other part
// type are never read into a turn. Session credentials live in another file in
// the state directory and are never opened.
var antigravityAdapter = &adapter{
	harness:   "antigravity",
	tag:       "antigravity/1",
	tested:    "1.5.25",
	supported: func(v string) bool { return majorVersion(v) == 1 },
}

// antigravitySchemaSource names the release the mapping follows. Fixtures under
// testdata/antigravity record the same value.
const antigravitySchemaSource = "Antigravity CLI 1.5.25 (synthetic conversation database)"

// antigravityStateDir is the one directory below the owner's home that holds
// conversations. The OAuth token, artifacts and history file sit beside it and
// never match the allowlist.
const antigravityStateDir = ".local/state/antigravity"

// antigravityConversationsDir is the only directory a conversation database
// may come from.
const antigravityConversationsDir = antigravityStateDir + "/conversations"

// antigravityConversationID is the canonical conversation id: a lowercase
// UUID, the same shape the file backed harnesses use.
var antigravityConversationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// antigravityConversationDBRel is the allowlisted path for one conversation.
func antigravityConversationDBRel(id string) string {
	return antigravityConversationsDir + "/" + id + ".db"
}

// antigravityRowID bounds what a row id may look like to be carried in a
// cursor.
var antigravityRowID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

const (
	maxAntigravityMessageBytes = 64 << 10 // a message row's JSON; content is in parts
	maxAntigravityPartBytes    = maxLineBytes
	maxAntigravityParts        = 256
	maxAntigravityScan         = 2000 // message rows one call may look at
	maxAntigravitySummaryRows  = 500
)

// antigravityHeld reports whether a message is still being written. A newest
// message with no parts yet, or an assistant message with neither a completion
// time nor an error, is not returned and is not passed by a cursor: the next
// call returns it once.
func antigravityHeld(msg opencodeMessage, parts int) bool {
	return opencodeHeld(msg, parts)
}

// antigravityTurn maps one message and its parts. A part that does not decode
// is a shape failure. Reasoning parts and every other non-conversation part
// type are skipped.
func antigravityTurn(row antRow, msg opencodeMessage, parts [][]byte) (rawTurn, outcome) {
	return opencodeTurn(ocRow{id: row.id, created: row.created}, msg, parts)
}

// antigravityRole is the closed set of roles that carry conversation.
func antigravityRole(role string) bool { return role == "user" || role == "assistant" }
