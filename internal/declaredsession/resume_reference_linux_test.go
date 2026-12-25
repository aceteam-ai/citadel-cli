//go:build linux

package declaredsession

import (
	"errors"
	"testing"
	"time"
)

// The reference survives as resume.json in the private session directory, and
// state.json carries only the id and a closed status vocabulary.
func TestResumeReferenceStoreRoundTrip(t *testing.T) {
	_, session := fixtureStore(t)
	if _, present, err := session.ReadResume(); present || err != nil {
		t.Fatal("fresh session has a reference")
	}
	ref := ResumeReference{Version: 1, Name: "fixture", Harness: resumeHarnessClaude, ID: "11111111-2222-4333-8444-555555555555", Source: "holder", RecordedAt: time.Now().UTC()}
	if err := session.WriteResume(ref); err != nil {
		t.Fatal(err)
	}
	got, present, err := session.ReadResume()
	if err != nil || !present || got.ID != ref.ID || !got.RecordedAt.Equal(ref.RecordedAt) {
		t.Fatalf("round trip: %#v %v", got, err)
	}
	for _, bad := range []ResumeReference{
		func() ResumeReference { r := ref; r.Name = "other"; return r }(),
		func() ResumeReference { r := ref; r.ID = "../x"; return r }(),
		func() ResumeReference { r := ref; r.Harness = "codex"; return r }(),
	} {
		if !errors.Is(session.WriteResume(bad), ErrUnsafe) {
			t.Fatalf("accepted %#v", bad)
		}
	}
	state := fixtureState()
	state.ResumeID, state.ResumeStatus = ref.ID, ResumeStatusUnavailable
	if err := session.WriteState(state); err != nil {
		t.Fatal(err)
	}
	if read, _, err := session.ReadState(); err != nil || read.ResumeID != ref.ID || read.ResumeStatus != ResumeStatusUnavailable {
		t.Fatalf("state: %#v %v", read, err)
	}
	state.ResumeStatus = "guessed"
	if session.WriteState(state) == nil {
		t.Fatal("accepted an unknown resume status")
	}
}
