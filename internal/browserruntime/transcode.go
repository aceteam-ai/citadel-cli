package browserruntime

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// TranscodeSpec describes the one-shot container that re-encodes a finished
// meeting recording to Opus (citadel-cli#1764). A per-session meeting container
// is removed before the audio backup runs, so the backup cannot exec into it;
// it runs ffmpeg from the same pinned image instead, with no network and only
// the meetings dir mounted.
type TranscodeSpec struct {
	// Image is the digest-pinned runtime image (the session's own image).
	Image string
	// UID and GID are the --user identity; non-zero, so the Opus file is owned
	// by the worker, like the WAV the session wrote.
	UID, GID int
	// MeetingsDir is the absolute host meetings dir, mounted rw at
	// WorkspaceMountPath.
	MeetingsDir string
	// In and Out are base names inside MeetingsDir (<name>.wav, <name>.opus).
	In, Out string
	// BitrateKbps is the Opus target bitrate.
	BitrateKbps int
	// UserNSKeepID adds --userns=keep-id (rootless podman).
	UserNSKeepID bool
}

var (
	transcodeInRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}\.wav$`)
	transcodeOutRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}\.opus$`)
)

// Args returns the engine argv (after the engine name). The container has no
// network, no capabilities, a read-only root and the image's ffmpeg as its
// entrypoint; it is removed when ffmpeg exits.
func (s TranscodeSpec) Args() ([]string, error) {
	if err := validateImage(s.Image); err != nil {
		return nil, err
	}
	if s.UID <= 0 || s.GID <= 0 {
		return nil, errors.New("browserruntime: transcode UID and GID must be non-zero")
	}
	d := s.MeetingsDir
	if !filepath.IsAbs(d) || filepath.Clean(d) != d || d == "/" || strings.ContainsAny(d, ",\n\r\"") {
		return nil, fmt.Errorf("browserruntime: meetings dir %q must be absolute, clean, not / and free of ',' and newlines", d)
	}
	if !transcodeInRe.MatchString(s.In) || !transcodeOutRe.MatchString(s.Out) {
		return nil, fmt.Errorf("browserruntime: transcode names %q -> %q are not plain .wav/.opus base names", s.In, s.Out)
	}
	if s.BitrateKbps < 6 || s.BitrateKbps > 510 {
		return nil, fmt.Errorf("browserruntime: opus bitrate %dk out of range", s.BitrateKbps)
	}
	args := []string{
		"run", "--rm",
		"--user", fmt.Sprintf("%d:%d", s.UID, s.GID),
		"--network", "none",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--pids-limit", "256",
		"--cpus", "1",
		"--memory", "1g",
		"--pull=never",
	}
	if s.UserNSKeepID {
		args = append(args, "--userns=keep-id")
	}
	args = append(args,
		"--mount", "type=bind,src="+d+",dst="+WorkspaceMountPath,
		"--entrypoint", "ffmpeg",
		s.Image,
		"-nostdin", "-y",
		"-i", WorkspaceMountPath+"/"+s.In,
		"-c:a", "libopus",
		"-b:a", strconv.Itoa(s.BitrateKbps)+"k",
		"-application", "voip",
		WorkspaceMountPath+"/"+s.Out,
	)
	return args, nil
}
