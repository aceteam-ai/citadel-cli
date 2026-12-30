package platform

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// maxConsolePending bounds the entries waiting for a preview.
	maxConsolePending = 100
	// consolePreviewWait is how long an entry waits. A page that hangs must
	// still show what it printed.
	consolePreviewWait = 2 * time.Second
)

// consoleQueue records one connection's events in order, holding back those
// whose object previews are still being fetched. An entry whose preview does
// not come is recorded with the object's class name.
type consoleQueue struct {
	ring   *consoleRing
	ws     *websocket.Conn // written by the reading goroutine only
	lastID int

	mu      sync.Mutex
	pending []*pendingConsole
}

type pendingConsole struct {
	consoleEvent
	at   float64
	want map[int]int // request id -> part index
}

func (q *consoleQueue) add(e consoleEvent, at float64) {
	p := &pendingConsole{consoleEvent: e, at: at, want: map[int]int{}}
	ids := map[int]string{}
	for part, object := range e.bare {
		q.lastID++
		p.want[q.lastID], ids[q.lastID] = part, object
	}
	q.mu.Lock()
	q.pending = append(q.pending, p)
	if len(q.pending) > maxConsolePending {
		q.pending[0].want = nil
	}
	q.drainLocked()
	q.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	for id, object := range ids {
		// Returning the object itself runs no page code: no getter, no toString.
		_ = q.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if q.ws.WriteJSON(map[string]any{"id": id, "method": "Runtime.callFunctionOn", "params": map[string]any{
			"objectId": object, "functionDeclaration": "function(){return this}", "generatePreview": true, "silent": true,
		}}) != nil {
			return // the read loop sees the dead connection and flushes
		}
	}
	time.AfterFunc(consolePreviewWait, func() {
		q.mu.Lock()
		p.want = nil
		q.drainLocked()
		q.mu.Unlock()
	})
}

// reply takes the answer to a preview request and returns the message's id, 0
// when it is not an answer.
func (q *consoleQueue) reply(raw []byte) int {
	var msg struct {
		ID     int `json:"id"`
		Result struct {
			Result remoteObject `json:"result"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.ID == 0 {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, p := range q.pending {
		if part, ok := p.want[msg.ID]; ok {
			delete(p.want, msg.ID)
			if o := msg.Result.Result; o.Preview != nil && o.previewable() {
				p.parts[part] = clipUTF8(o.text(), MaxConsoleTextBytes)
				p.Text = strings.Join(p.parts, " ")
			}
			break
		}
	}
	q.drainLocked()
	return msg.ID
}

// flush records everything still waiting.
func (q *consoleQueue) flush() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, p := range q.pending {
		p.want = nil
	}
	q.drainLocked()
}

func (q *consoleQueue) drainLocked() {
	for len(q.pending) > 0 && len(q.pending[0].want) == 0 {
		q.ring.add(q.pending[0].ConsoleEntry, q.pending[0].at)
		q.pending[0] = nil
		q.pending = q.pending[1:]
	}
}
