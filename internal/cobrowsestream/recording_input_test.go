package cobrowsestream

import (
	"testing"
	"time"
)

type recordingInputSession struct {
	*fakeSession
	paused chan string
}

func (s *recordingInputSession) PauseRecordingForInput(id string) {
	select {
	case s.paused <- id:
	default:
	}
}

func TestRecordingInputPausesForObservingViewer(t *testing.T) {
	chrome := newFakeChrome()
	defer chrome.close()
	session := &recordingInputSession{
		fakeSession: &fakeSession{port: 9222, attachable: true},
		paused:      make(chan string, 1),
	}
	server := newHarness(t, session, chrome)
	viewer, _, err := dialViewer(t, server, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	if err := viewer.WriteJSON(InputMessage{Type: InputTypeKey, KeyEvent: "keyDown", Key: "a", Text: "a"}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-session.paused:
		if id != "cb-1" {
			t.Fatalf("paused session %q", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("observing viewer input did not pause recording")
	}
}
