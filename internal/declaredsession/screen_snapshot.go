package declaredsession

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ScreenSnapshot is sensitive local output, returned only by an explicit
// screen read. It never belongs in persisted State, events or diagnostics.
type ScreenSnapshot struct {
	Input InputObservation `json:"input"`
	Text  string           `json:"text"`
}

func (ScreenSnapshot) String() string   { return "declared session local screen" }
func (ScreenSnapshot) GoString() string { return "declared session local screen" }

func (s ScreenSnapshot) valid(incarnation string, generation uint64, now time.Time) bool {
	if !s.Input.valid(incarnation, generation, now) || len(s.Text) > maxScreenText || !utf8.ValidString(s.Text) {
		return false
	}
	for _, r := range s.Text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false // Plain text only, never terminal control sequences.
		}
	}
	return true
}

func (h *holder) screenSnapshot() (ScreenSnapshot, error) {
	now := time.Now().UTC()
	observation := h.observeScreen()
	if !observation.ScreenAvailable {
		return ScreenSnapshot{}, ErrUnavailable
	}
	// The renderer joins rows with CRLF. Return plain newlines; any remaining
	// terminal control characters are refused by the bounded wire validator.
	result := ScreenSnapshot{Input: h.inputObservation(now, observation), Text: strings.ReplaceAll(observation.Text, "\r\n", "\n")}
	if !result.valid(h.state.Incarnation, h.state.ChildGeneration, now) {
		return ScreenSnapshot{}, ErrUnavailable
	}
	return result, nil
}

func (c *Client) Screen(ctx context.Context) (ScreenSnapshot, error) {
	request := frame("screen")
	request.Incarnation = c.hello.Incarnation
	reply, err := c.request(ctx, request)
	if err != nil || reply.Op != "screen" || reply.ScreenSnapshot == nil || reply.InputObservation != nil || reply.State != nil || reply.Hello != nil || reply.Incarnation != "" || reply.ReadOnly || reply.TakeControl || reply.Cols != 0 || reply.Rows != 0 || len(reply.Data) != 0 || reply.Reason != "" || reply.Sequence != 0 || !reply.ScreenSnapshot.valid(c.hello.Incarnation, c.hello.ChildGeneration, time.Now()) {
		return ScreenSnapshot{}, ErrProtocol
	}
	return *reply.ScreenSnapshot, nil
}

func readPeerScreen(ctx context.Context, peer managerPeer, live State) (ScreenSnapshot, error) {
	reader, ok := peer.(interface {
		Screen(context.Context) (ScreenSnapshot, error)
	})
	if !ok {
		return ScreenSnapshot{}, ErrUnavailable
	}
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	value, err := reader.Screen(probeCtx)
	if err != nil || !value.valid(live.Incarnation, live.ChildGeneration, time.Now()) {
		return ScreenSnapshot{}, ErrUnavailable
	}
	return value, nil
}

// Screen shares status's independent scope/peer proof, but never requests a
// snapshot on list, status, readiness or lifecycle paths. Failures carry no text.
func (m *Manager) Screen(ctx context.Context, name string) (ScreenSnapshot, error) {
	_, declaration, err := m.declaration(name)
	if err != nil {
		return ScreenSnapshot{}, err
	}
	if !oneOf(declaration.Attach.Local, "interactive", "readonly") {
		return ScreenSnapshot{}, ErrRole
	}
	session, err := m.store.OpenSession(name, false)
	if err != nil {
		return ScreenSnapshot{}, ErrUnavailable
	}
	defer session.Close()
	var snapshot ScreenSnapshot
	read := false
	_, _, err = m.observeWithPeer(ctx, declaration, session, false, func(peer managerPeer, status ManagedStatus) error {
		if status.Classification != "running" {
			return ErrUnavailable
		}
		value, readErr := readPeerScreen(ctx, peer, status.State)
		if readErr != nil {
			return readErr
		}
		snapshot, read = value, true
		return nil
	})
	if err != nil || !read {
		return ScreenSnapshot{}, ErrUnavailable
	}
	return snapshot, nil
}
