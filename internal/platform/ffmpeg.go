package platform

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// ErrFFmpegNotFound is returned by FindFFmpeg when no ffmpeg binary is found.
var ErrFFmpegNotFound = errors.New("ffmpeg not found")

// ffmpegProbe is the injected view of the machine FindFFmpeg reads.
type ffmpegProbe struct {
	goos     string
	getenv   func(string) string
	isFile   func(string) bool
	lookPath func(string) (string, error)
}

// FindFFmpeg returns the ffmpeg binary the co-browse segment encoder runs.
// `citadel doctor` calls the same function, so its answer matches the encoder.
func FindFFmpeg() (string, error) {
	return discoverFFmpeg(ffmpegProbe{
		goos:   runtime.GOOS,
		getenv: os.Getenv,
		isFile: func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.Mode().IsRegular()
		},
		lookPath: exec.LookPath,
	})
}

// discoverFFmpeg looks on PATH. On Windows it then tries the winget link
// directories (per-user, then machine): a worker started before
// `winget install` keeps its old PATH and would otherwise miss the binary.
// Only directories owned by the user or an administrator are searched, never
// one any local account can create, such as C:\ffmpeg.
func discoverFFmpeg(p ffmpegProbe) (string, error) {
	if path, err := p.lookPath("ffmpeg"); err == nil && path != "" {
		return path, nil
	}
	if p.goos == "windows" {
		for _, c := range []struct {
			env string
			rel []string
		}{
			{"LOCALAPPDATA", []string{"Microsoft", "WinGet", "Links", "ffmpeg.exe"}},
			{"ProgramFiles", []string{"WinGet", "Links", "ffmpeg.exe"}},
		} {
			root := strings.TrimSpace(p.getenv(c.env))
			if root == "" {
				continue
			}
			if path := winJoin(append([]string{root}, c.rel...)...); p.isFile(path) {
				return path, nil
			}
		}
	}
	return "", ErrFFmpegNotFound
}

// FFmpegInstallHint is the install instruction for goos.
func FFmpegInstallHint(goos string) string {
	switch goos {
	case "windows":
		return "install it with 'winget install Gyan.FFmpeg'"
	case "darwin":
		return "install it with 'brew install ffmpeg'"
	default:
		return "install the ffmpeg package with your package manager"
	}
}
