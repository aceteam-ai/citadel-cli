// internal/platform/meeting_session_container.go
//
// Per-session browser-runtime containers for meetings (citadel-cli#1764, C6 of
// #1757). Each MEETING_JOIN gets its own container from the pinned image, with
// its own meetingd, PulseAudio and CDP, on a fresh per-session network, instead
// of sharing the fixed-port citadel-meeting module.
//
// The container runner owns the lifecycle here as for co-browse: the run
// contract comes from browserruntime.RunSpec (sandbox required, loopback-only
// dynamic publishes), the network is created fresh and checked for isolation,
// and the CDP identity is verified against the browser inside the container.
// Unlike a co-browse launch, the meetingd session (and with it the browser) is
// created by the caller, which owns the recording; the caller then calls
// VerifyCDP and finally Close, which removes the container and its network.
package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/browserruntime"
)

const meetingContainerNamePrefix = "aceteam-brm-"

// meetingSessionPurposes are the purposes LaunchMeetingSession accepts.
var meetingSessionPurposes = map[string]bool{"meeting": true, "huddle": true}

// MeetingSessionContainer is one running per-session meeting container.
type MeetingSessionContainer struct {
	// SessionID is the container's session label (not meetingd's session id).
	SessionID string
	// ControlPort and CDPPort are the 127.0.0.1 host ports published for
	// meetingd and the CDP forwarder.
	ControlPort, CDPPort int

	r       *containerRunner
	cid     string
	network string
	dir     string

	mu     sync.Mutex
	closed bool
}

// meetingRunner returns the configured container runner, or an error naming
// why per-session meeting containers are unavailable.
func meetingRunner(allowPull bool) (*containerRunner, error) {
	browserSelector.mu.Lock()
	r := browserSelector.container
	browserSelector.mu.Unlock()
	if r == nil {
		return nil, errNoContainerRuntime
	}
	if err := r.healthy(allowPull); err != nil {
		return nil, err
	}
	return r, nil
}

// MeetingSessionRuntimeReady reports whether a meeting can run in its own
// browser-runtime container now. It may pull the pinned image, like the
// co-browse admission path. A nil error is the only "yes".
func MeetingSessionRuntimeReady() error {
	_, err := meetingRunner(true)
	return err
}

// newMeetingSessionID is a var so tests can pin the id.
var newMeetingSessionID = func() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "mtg-" + hex.EncodeToString(b[:]), nil
}

// LaunchMeetingSession starts one meeting container. meetingsDir, when set, is
// the existing absolute host dir mounted rw at the image's meetings path, where
// meetingd writes the recording. The browser is not started: the caller creates
// the meetingd session on ControlPort.
func LaunchMeetingSession(ctx context.Context, purpose, meetingsDir string) (*MeetingSessionContainer, error) {
	r, err := meetingRunner(true)
	if err != nil {
		return nil, err
	}
	return r.launchMeeting(ctx, purpose, meetingsDir)
}

func (r *containerRunner) launchMeeting(ctx context.Context, purpose, meetingsDir string) (_ *MeetingSessionContainer, err error) {
	if !meetingSessionPurposes[purpose] {
		return nil, fmt.Errorf("meeting container: invalid purpose %q", purpose)
	}
	if meetingsDir != "" {
		fi, serr := os.Lstat(meetingsDir)
		if serr != nil {
			return nil, fmt.Errorf("meeting container: meetings dir: %w", serr)
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("meeting container: meetings dir is not a plain directory")
		}
	}
	id, err := newMeetingSessionID()
	if err != nil {
		return nil, err
	}
	// A private dir for the seccomp profile the engine reads at `run` time.
	dir, err := os.MkdirTemp("", "citadel-meeting-rt-")
	if err != nil {
		return nil, fmt.Errorf("meeting container dir: %w", err)
	}
	c := &MeetingSessionContainer{SessionID: id, r: r, dir: dir, network: browserruntime.NetworkName(id)}
	defer func() {
		if err != nil {
			if cerr := c.Close(); cerr != nil {
				log.Printf("[meeting] cleanup of failed container launch %s: %v", id, cerr)
			}
		}
	}()
	seccompPath, err := browserruntime.WriteSeccompProfile(dir)
	if err != nil {
		return nil, err
	}
	owner := r.ownerFor(os.TempDir())
	spec := browserruntime.RunSpec{
		SeccompProfile: seccompPath, Browser: browserruntime.DefaultBrowser,
		Image: r.imageForRun(), Network: c.network, SessionID: id, Purpose: purpose,
		UID: r.uid, GID: r.gid, WorkspaceMeetingsDir: meetingsDir,
		Name: meetingContainerNamePrefix + id, Owner: owner,
		DiskCacheMB: r.limits.DiskCacheMB, UserNSKeepID: r.podman,
		ShmSize: r.limits.ShmSize, CPUs: r.limits.CPUs, Memory: r.limits.Memory,
	}
	args, err := spec.Args()
	if err != nil {
		return nil, err
	}
	netArgs := []string{"network", "create", "--driver", "bridge",
		"--label", browserruntime.LabelRuntime + "=1", "--label", browserruntime.LabelSession + "=" + id,
		"--label", browserruntime.LabelPurpose + "=" + purpose, "--label", browserruntime.LabelOwner + "=" + owner}
	if r.podman {
		netArgs = append(netArgs, "--opt", "isolate=strict")
	}
	if _, err = r.call(ctx, append(netArgs, c.network)...); err != nil {
		c.network = "" // never created by us; "already exists" is not ours to remove
		return nil, fmt.Errorf("create meeting session network: %w", err)
	}
	out, err := r.call(ctx, args...)
	if short := lastLine(out); containerIDRe.MatchString(short) {
		c.cid = short
	}
	if err != nil {
		if c.cid == "" {
			c.cid = r.meetingContainerByName(id, purpose, owner)
		}
		return nil, fmt.Errorf("start meeting container: %w", err)
	}
	if c.cid == "" {
		c.cid = r.meetingContainerByName(id, purpose, owner)
		return nil, errors.New("engine returned an unexpected container id")
	}
	if c.cid, err = r.fullID(ctx, c.cid); err != nil {
		return nil, err
	}
	if c.ControlPort, err = r.publishedPort(ctx, c.cid, browserruntime.ControlContainerPort); err != nil {
		return nil, err
	}
	if c.CDPPort, err = r.publishedPort(ctx, c.cid, browserruntime.CDPContainerPort); err != nil {
		return nil, err
	}
	if err = r.checkIsolation(ctx, c.cid, id); err != nil {
		return nil, err
	}
	return c, nil
}

// meetingContainerByName finds a container a failed `run` may still have
// created, by its deterministic name, and returns its id only when its labels
// prove it is this session's.
func (r *containerRunner) meetingContainerByName(id, purpose, owner string) string {
	ctx, cancel := context.WithTimeout(context.Background(), containerEngineCallLimit)
	defer cancel()
	d, err := r.inspect(ctx, meetingContainerNamePrefix+id)
	if err != nil || !containerIDRe.MatchString(d.ID) {
		return ""
	}
	l := d.Config.Labels
	if l[browserruntime.LabelRuntime] != "1" || l[browserruntime.LabelSession] != id ||
		l[browserruntime.LabelPurpose] != purpose || l[browserruntime.LabelOwner] != owner {
		return ""
	}
	return d.ID
}

// BaseURL is meetingd's loopback control URL for this session.
func (c *MeetingSessionContainer) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", c.ControlPort)
}

// VerifyCDP proves the browser on CDPPort is the one inside this container.
// Call it once the meetingd session has started the browser.
func (c *MeetingSessionContainer) VerifyCDP(ctx context.Context) error {
	_, err := c.r.verifyCDPIdentity(ctx, c.cid, c.CDPPort, "")
	return err
}

// CDPHostPort is the 127.0.0.1 host port of the session's CDP forwarder.
func (c *MeetingSessionContainer) CDPHostPort() int { return c.CDPPort }

// Close removes the container, its network and the private dir. Once it has
// succeeded it is a no-op; after a failure a later call tries again. The
// recording in the mounted meetings dir stays.
func (c *MeetingSessionContainer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	var errs []error
	if c.cid != "" || c.network != "" {
		errs = append(errs, c.r.removeSession(c.cid, c.network))
	}
	if c.dir != "" && strings.HasPrefix(filepath.Base(c.dir), "citadel-meeting-rt-") {
		if err := os.RemoveAll(c.dir); err != nil {
			errs = append(errs, err)
		}
	}
	err := errors.Join(errs...)
	c.closed = err == nil
	return err
}

// MeetingTranscodeArgs returns the engine argv that re-encodes in (a .wav base
// name in meetingsDir) to out (an .opus base name) with the pinned runtime
// image's ffmpeg in a one-shot container (browserruntime.TranscodeSpec). It
// does not pull: the image is present whenever a session ran.
func MeetingTranscodeArgs(meetingsDir, in, out string, bitrateKbps int) ([]string, error) {
	browserSelector.mu.Lock()
	r := browserSelector.container
	browserSelector.mu.Unlock()
	if r == nil {
		return nil, errNoContainerRuntime
	}
	return browserruntime.TranscodeSpec{
		Image: r.imageForRun(), UID: r.uid, GID: r.gid, MeetingsDir: meetingsDir,
		In: in, Out: out, BitrateKbps: bitrateKbps, UserNSKeepID: r.podman,
	}.Args()
}
