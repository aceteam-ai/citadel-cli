package platform

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/browserruntime"
)

func pinMeetingSessionID(t *testing.T) {
	t.Helper()
	old := newMeetingSessionID
	newMeetingSessionID = func() (string, error) { return testSID, nil }
	t.Cleanup(func() { newMeetingSessionID = old })
}

func runArgs(f *fakeEngine) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c[0] == "run" {
			return c
		}
	}
	return nil
}

func TestLaunchMeetingSessionContract(t *testing.T) {
	pinMeetingSessionID(t)
	f := &fakeEngine{}
	r := newTestRunner(f, false)
	r.startBrowser = func(context.Context, int, string) error {
		t.Error("the meeting launch must not start the browser; the caller creates the meetingd session")
		return nil
	}
	meetings := t.TempDir()
	c, err := r.launchMeeting(context.Background(), "meeting", meetings)
	if err != nil {
		t.Fatal(err)
	}
	if c.ControlPort != 41000 || c.CDPPort != 41001 || c.cid != testCID {
		t.Fatalf("container %+v", c)
	}
	if c.BaseURL() != "http://127.0.0.1:41000" {
		t.Fatalf("base url %q", c.BaseURL())
	}
	if ni, ri := f.index("network", "create"), f.index("run"); ni < 0 || ni > ri {
		t.Fatal("network must be created before the container")
	}
	j := " " + strings.Join(runArgs(f), " ") + " "
	for _, want := range []string{
		" " + browserruntime.LabelPurpose + "=meeting ",
		" --name " + meetingContainerNamePrefix + testSID + " ",
		" --mount type=bind,src=" + meetings + ",dst=" + browserruntime.WorkspaceMountPath + " ",
		" MEETING_REQUIRE_SANDBOX=1 ",
		" --network " + browserruntime.NetworkName(testSID) + " ",
		" -p 127.0.0.1::8102 ",
	} {
		if !strings.Contains(j, want) {
			t.Errorf("run argv missing %q: %s", want, j)
		}
	}
	if _, err := os.Stat(c.dir); err != nil {
		t.Fatalf("private dir must exist while the session runs: %v", err)
	}
	if err := c.VerifyCDP(context.Background()); err != nil {
		t.Fatalf("verify cdp: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if f.has("rm", "-f", testCID) != 1 || f.has("network", "rm", browserruntime.NetworkName(testSID)) != 1 {
		t.Fatalf("close must remove the container and its network: %v", f.calls)
	}
	if _, err := os.Stat(c.dir); !os.IsNotExist(err) {
		t.Fatalf("private dir must be removed, stat err %v", err)
	}
	if err := c.Close(); err != nil || f.has("rm", "-f", testCID) != 1 {
		t.Fatal("close must be idempotent")
	}
}

func TestLaunchMeetingSessionVerifyCDPImpostor(t *testing.T) {
	pinMeetingSessionID(t)
	f := &fakeEngine{}
	r := newTestRunner(f, false)
	c, err := r.launchMeeting(context.Background(), "huddle", "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if strings.Contains(strings.Join(runArgs(f), " "), browserruntime.WorkspaceMountPath) {
		t.Error("no meetings mount without a meetings dir")
	}
	f.mu.Lock()
	f.inContext = "OTHER"
	f.mu.Unlock()
	if err := c.VerifyCDP(context.Background()); !errors.Is(err, errCDPImpostor) {
		t.Fatalf("want impostor, got %v", err)
	}
}

func TestLaunchMeetingSessionFailuresCleanUp(t *testing.T) {
	pinMeetingSessionID(t)
	for name, f := range map[string]*fakeEngine{
		"run fails":       {failOn: "run"},
		"shared network":  {members: testCID + "\nbbbbbbbbbbbb"},
		"port read fails": {failOn: "port"},
	} {
		r := newTestRunner(f, false)
		c, err := r.launchMeeting(context.Background(), "meeting", "")
		if err == nil || c != nil {
			t.Fatalf("%s: want failure", name)
		}
		if f.has("network", "rm", browserruntime.NetworkName(testSID)) != 1 {
			t.Errorf("%s: the session network must be removed", name)
		}
		if name != "run fails" && f.has("rm", "-f", testCID) != 1 {
			t.Errorf("%s: the container must be removed", name)
		}
	}
}

func TestLaunchMeetingSessionRefusesBeforeEngine(t *testing.T) {
	pinMeetingSessionID(t)
	f := &fakeEngine{}
	r := newTestRunner(f, false)
	if _, err := r.launchMeeting(context.Background(), "cobrowse", ""); err == nil {
		t.Error("cobrowse is not a meeting purpose")
	}
	if _, err := r.launchMeeting(context.Background(), "meeting", "/nonexistent/meetings-dir"); err == nil {
		t.Error("a missing meetings dir must be refused")
	}
	if len(f.calls) != 0 {
		t.Fatalf("no engine call expected: %v", f.calls)
	}
}

func TestLaunchMeetingSessionNetworkCreateFailureKeepsForeignNetwork(t *testing.T) {
	pinMeetingSessionID(t)
	f := &fakeEngine{failOn: "network create"}
	r := newTestRunner(f, false)
	if _, err := r.launchMeeting(context.Background(), "meeting", ""); err == nil {
		t.Fatal("want failure")
	}
	if f.has("network", "rm") != 0 || f.has("run") != 0 {
		t.Fatalf("a network we did not create is not ours to remove: %v", f.calls)
	}
}

func TestMeetingTranscodeArgs(t *testing.T) {
	browserSelector.mu.Lock()
	old := browserSelector.container
	browserSelector.container = nil
	browserSelector.mu.Unlock()
	t.Cleanup(func() {
		browserSelector.mu.Lock()
		browserSelector.container = old
		browserSelector.mu.Unlock()
	})
	if _, err := MeetingTranscodeArgs("/srv/m", "a.wav", "a.opus", 24); !errors.Is(err, errNoContainerRuntime) {
		t.Fatalf("want no runtime, got %v", err)
	}
	if err := MeetingSessionRuntimeReady(); !errors.Is(err, errNoContainerRuntime) {
		t.Fatalf("want no runtime, got %v", err)
	}
	browserSelector.mu.Lock()
	browserSelector.container = newTestRunner(&fakeEngine{}, true)
	browserSelector.mu.Unlock()
	args, err := MeetingTranscodeArgs("/srv/m", "a.wav", "a.opus", 24)
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(args, " ")
	for _, want := range []string{"--user 1000:1000", testImage, "--userns=keep-id", "--network none"} {
		if !strings.Contains(j, want) {
			t.Errorf("missing %q in %s", want, j)
		}
	}
}
