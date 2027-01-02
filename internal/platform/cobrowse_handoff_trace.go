package platform

import "time"

// The trace stays in memory in this foundation slice. The browser event producer,
// authorized read, and approved seven-day node storage are later slices.
const maxHandoffTraceEvents = 128

type handoffTraceEvent struct {
	at         time.Time
	kind       string
	origin     string
	targetKind string
}

type handoffTrace struct {
	active bool
	events []handoffTraceEvent
}

// appendHandoffTraceLocked accepts only a small metadata vocabulary. The raw
// browser URL is reduced to a web origin before it enters the trace. Page text,
// selectors, typed values, and arbitrary browser strings have no field here.
// Caller holds the session lock.
func (s *cobrowseSession) appendHandoffTraceLocked(kind, rawURL, targetKind string) bool {
	trace := s.handoffTrace
	if trace == nil || !trace.active || !s.explicitHandoff || s.proc == nil ||
		len(trace.events) >= maxHandoffTraceEvents {
		return false
	}
	event := handoffTraceEvent{at: time.Now().UTC(), kind: kind}
	switch kind {
	case "navigation":
		event.origin = verifiedChooserOrigin(rawURL)
		if event.origin == "" {
			return false
		}
	case "click":
		switch targetKind {
		case "button", "link", "input", "other":
			event.targetKind = targetKind
		default:
			return false
		}
	default:
		return false
	}
	trace.events = append(trace.events, event)
	return true
}

// endHandoffTraceLocked closes capture but retains the bounded in-memory events
// until the session is removed. Caller holds the session lock.
func (s *cobrowseSession) endHandoffTraceLocked() {
	if s.handoffTrace != nil {
		s.handoffTrace.active = false
	}
}
