package sessiontranscript

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// Bounds. These are part of the contract: tests pin them.
const (
	MaxPageBytes     = 64 << 10 // marshaled size of a whole page
	MaxPageTurns     = 50
	MaxTurnTextBytes = 32 << 10
	ToolEdgeBytes    = 2 << 10 // kept from each end of a tool result
	DigestRunes      = 280

	// TruncationMarker ends any text that was cut to fit a cap.
	TruncationMarker = "…[truncated]"

	pageEnvelopeReserve = 2 << 10
	maxToolSummary      = 8 << 10
	maxToolCallBytes    = 512
	maxLineBytes        = 4 << 20
	chunkBytes          = 64 << 10
	defaultReadBudget   = 32 << 20
	summaryReadBudget   = 4 << 20
	maxHeadBytes        = 1 << 20
)

var (
	// ErrCursor means a cursor was malformed, bound to another session, or
	// not at a line boundary of the current file.
	ErrCursor = errors.New("transcript cursor invalid")
	// ErrUnavailable means the transcript could not be read.
	ErrUnavailable = errors.New("transcript unavailable")
	// ErrNotFound means no session file with that exact identifier exists.
	ErrNotFound = errors.New("transcript not found")
	// ErrAmbiguous means more than one file carries that identifier.
	ErrAmbiguous = errors.New("transcript identifier is ambiguous")
	// ErrRefused means the file is outside the allowlist, a symlink, or not
	// owned by this user.
	ErrRefused = errors.New("transcript refused")
	// ErrHarness means the harness is not supported.
	ErrHarness = errors.New("unsupported harness")
)

// Fixed degraded reasons. They never carry harness-supplied text.
const (
	ReasonVersion = "unsupported_schema_version"
	ReasonShape   = "unrecognized_shape"
)

// Turn is one normalized message.
type Turn struct {
	Role             string `json:"role"` // user, assistant or tool
	Time             string `json:"time,omitempty"`
	Text             string `json:"text"`
	ToolSummary      string `json:"tool_summary,omitempty"`
	HarnessMessageID string `json:"harness_message_id,omitempty"`
	Truncated        bool   `json:"truncated"`
}

// Page is one bounded read. Turns are oldest first within the page.
type Page struct {
	Harness        string `json:"harness"`
	SessionID      string `json:"session_id"`
	AdapterVersion string `json:"adapter_version"`
	Turns          []Turn `json:"turns"`
	// Older continues backwards. Empty when the start was reached or nothing
	// complete exists yet.
	Older string `json:"cursor,omitempty"`
	// Newer continues forward with After. It names the end of the newest
	// complete line this page covered.
	Newer string `json:"newer_cursor,omitempty"`
	// StartReached is true when no older complete line remains.
	StartReached bool `json:"start_reached"`
	// More is true on a forward page when the caps stopped before the end.
	More bool `json:"more,omitempty"`
	// Truncated is true when any turn was shortened.
	Truncated bool `json:"truncated"`
	// Bounded is true when the per-call read budget ended the page early.
	Bounded        bool   `json:"bounded,omitempty"`
	Degraded       bool   `json:"degraded"`
	DegradedReason string `json:"degraded_reason,omitempty"`
	// Skipped counts complete lines that were too large or unreadable.
	Skipped int `json:"skipped,omitempty"`
}

// Index is the per-session summary a platform index may keep.
type Index struct {
	Harness        string `json:"harness"`
	SessionID      string `json:"session_id"`
	AdapterVersion string `json:"adapter_version"`
	// Turns counts turns in the bounded tail window. It is the exact total
	// only when TurnsExact is true; otherwise it is a lower bound.
	Turns       int    `json:"turns"`
	TurnsExact  bool   `json:"turns_exact"`
	LastTurnAt  string `json:"last_turn_at,omitempty"`
	Bytes       int64  `json:"bytes"`
	Digest      string `json:"digest,omitempty"`
	Degraded    bool   `json:"degraded"`
	DegradedWhy string `json:"degraded_reason,omitempty"`
}

// Source is the random access view of a transcript file.
type Source interface {
	ReadAt(p []byte, off int64) (int, error)
	// Size returns the current length. It is read again on every call so a
	// growing file is seen.
	Size() (int64, error)
}

type cursor struct {
	off  int64
	skip bool // off is inside an oversized line that is being discarded
}

func cursorCheck(harness, id string, c cursor) string {
	sum := sha256.Sum256([]byte("sessiontranscript|1|" + harness + "|" + id + "|" + strconv.FormatInt(c.off, 10) + "|" + strconv.FormatBool(c.skip)))
	return hex.EncodeToString(sum[:4])
}

func encodeCursor(harness, id string, c cursor) string {
	flag := "l"
	if c.skip {
		flag = "s"
	}
	return "t1." + strconv.FormatInt(c.off, 10) + "." + flag + "." + cursorCheck(harness, id, c)
}

func decodeCursor(harness, id, s string) (cursor, error) {
	parts := strings.Split(s, ".")
	if len(parts) != 4 || parts[0] != "t1" || (parts[2] != "l" && parts[2] != "s") {
		return cursor{}, ErrCursor
	}
	off, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || off < 0 || strconv.FormatInt(off, 10) != parts[1] {
		return cursor{}, ErrCursor
	}
	c := cursor{off: off, skip: parts[2] == "s"}
	if cursorCheck(harness, id, c) != parts[3] {
		return cursor{}, ErrCursor
	}
	return c, nil
}
