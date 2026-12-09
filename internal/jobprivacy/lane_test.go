package jobprivacy

import "testing"

func TestRetainedDropsLaneMessageOnly(t *testing.T) {
	payload := map[string]any{"message": "text", "offer_id": "o", PasscodeKey: "p"}
	got, changed := Retained(LaneOperation, payload)
	if !changed || got["message"] != nil || got[PasscodeKey] != nil || got["offer_id"] != "o" || payload["message"] != "text" {
		t.Fatalf("retained %v changed=%v input=%v", got, changed, payload)
	}
	if _, changed := Retained(LaneOperation, map[string]any{"operation": "capture"}); changed {
		t.Fatal("capture payload changed")
	}
	if got, changed := Retained("INSTANCE_MESSAGE", map[string]any{"message": "kept"}); changed || got["message"] != "kept" {
		t.Fatal("other job type lost its message")
	}
	if Text(LaneOperation, payload, "saw text here") != "saw [REDACTED] here" {
		t.Fatal("reflected message not redacted")
	}
}

func TestSessionSearchQueryIsNeverRetained(t *testing.T) {
	payload := map[string]any{"query": "private topic", "requester_user_id": "owner"}
	got, changed := Retained(SessionSearch, payload)
	if !changed || got["query"] != nil || got["requester_user_id"] != "owner" || payload["query"] != "private topic" {
		t.Fatal("query survived retained projection")
	}
	if text := Text(SessionSearch, payload, "failed for private topic"); text != "failed for [REDACTED]" {
		t.Fatal("query survived error projection")
	}
}

func TestRetainedDropsLaneBindTicket(t *testing.T) {
	const ticket = "0123456789abcdef0123456789abcdef"
	payload := map[string]any{"operation": "verify", LaneTicketKey: ticket, "expected_label": "lane-a"}
	got, changed := Retained(LaneOperation, payload)
	if !changed || got[LaneTicketKey] != nil || got["expected_label"] != "lane-a" || payload[LaneTicketKey] != ticket {
		t.Fatalf("retained %v changed=%v input=%v", got, changed, payload)
	}
	if Payload(LaneOperation, payload)[LaneTicketKey] != nil {
		t.Fatal("retained payload kept the ticket")
	}
	if Text(LaneOperation, payload, "refused "+ticket) != "refused [REDACTED]" {
		t.Fatal("reflected ticket not redacted")
	}
	if _, changed := Retained("INSTANCE_MESSAGE", map[string]any{LaneTicketKey: "kept"}); changed {
		t.Fatal("another job type lost its ticket field")
	}
}

func TestRetainedDropsTranscriptCursorOnlyForTranscriptRead(t *testing.T) {
	const cursor = "t1.123456.l.deadbeef"
	payload := map[string]any{"lane": "lane-a", TranscriptCursorKey: cursor, PasscodeKey: "p", "direction": "older"}
	got, changed := Retained(SessionTranscriptRead, payload)
	if !changed || got[TranscriptCursorKey] != nil || got[PasscodeKey] != nil || got["lane"] != "lane-a" || payload[TranscriptCursorKey] != cursor {
		t.Fatalf("retained %v changed=%v input=%v", got, changed, payload)
	}
	if Payload(SessionTranscriptRead, payload)[TranscriptCursorKey] != nil {
		t.Fatal("retained payload kept the cursor")
	}
	if Text(SessionTranscriptRead, payload, "bad "+cursor) != "bad [REDACTED]" {
		t.Fatal("reflected cursor not redacted")
	}
	if got, changed := Retained("MODEL_CACHE_PULL", map[string]any{TranscriptCursorKey: "kept"}); changed || got[TranscriptCursorKey] != "kept" {
		t.Fatal("another job type lost its cursor field")
	}
}
