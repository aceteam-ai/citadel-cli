package platform

import (
	"errors"
	"testing"
)

func TestDiscoverFFmpeg(t *testing.T) {
	const user = `C:\Users\u\AppData\Local\Microsoft\WinGet\Links\ffmpeg.exe`
	const machine = `C:\Program Files\WinGet\Links\ffmpeg.exe`
	for _, tc := range []struct {
		name, goos, onPath string
		files              []string
		noEnv              bool
		want               string
	}{
		{name: "PATH wins", goos: "windows", onPath: `D:\bin\ffmpeg.exe`, files: []string{user}, want: `D:\bin\ffmpeg.exe`},
		{name: "winget user before machine", goos: "windows", files: []string{machine, user}, want: user},
		{name: "winget machine", goos: "windows", files: []string{machine}, want: machine},
		{name: "windows missing", goos: "windows"},
		{name: "windows without environment", goos: "windows", files: []string{user, machine}, noEnv: true},
		{name: "linux PATH", goos: "linux", onPath: "/usr/bin/ffmpeg", want: "/usr/bin/ffmpeg"},
		{name: "linux ignores windows locations", goos: "linux", files: []string{user, machine}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := discoverFFmpeg(ffmpegProbe{
				goos: tc.goos,
				getenv: func(k string) string {
					if tc.noEnv {
						return ""
					}
					return baseWinEnv()[k]
				},
				isFile: func(p string) bool {
					for _, f := range tc.files {
						if f == p {
							return true
						}
					}
					return false
				},
				lookPath: func(name string) (string, error) {
					if name != "ffmpeg" || tc.onPath == "" {
						return "", errors.New("missing")
					}
					return tc.onPath, nil
				},
			})
			if got != tc.want || (tc.want == "") != errors.Is(err, ErrFFmpegNotFound) {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
