package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var pngMagic = []byte("\x89PNG\r\n\x1a\nfake")

func TestCaptureDarwin_UsesAbsoluteToolAndSilentPNG(t *testing.T) {
	var gotPath string
	var gotArgs []string
	var dir string
	run := func(ctx context.Context, path string, args []string) (string, error) {
		gotPath, gotArgs = path, args
		out := args[len(args)-1]
		dir = filepath.Dir(out)
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat temp dir: %v", err)
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Errorf("temp dir perm = %o, want 700", perm)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("capture context has no deadline")
		}
		return "", os.WriteFile(out, pngMagic, 0o600)
	}
	data, err := captureDarwin(context.Background(), run)
	if err != nil {
		t.Fatalf("captureDarwin: %v", err)
	}
	if string(data) != string(pngMagic) {
		t.Errorf("data = %q", data)
	}
	if gotPath != "/usr/sbin/screencapture" {
		t.Errorf("path = %q, want the absolute system tool", gotPath)
	}
	want := []string{"-x", "-t", "png"}
	if strings.Join(gotArgs[:3], " ") != strings.Join(want, " ") {
		t.Errorf("args = %v, want prefix %v", gotArgs, want)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("temp dir %s not removed (err=%v)", dir, err)
	}
}

func TestCaptureDarwin_PermissionRefusalNamesScreenRecording(t *testing.T) {
	cases := map[string]macCaptureRunner{
		"stderr message": func(context.Context, string, []string) (string, error) {
			return "could not create image from display\n", errors.New("exit status 1")
		},
		"clean exit, no file": func(context.Context, string, []string) (string, error) {
			return "", nil
		},
		"clean exit, empty file": func(_ context.Context, _ string, args []string) (string, error) {
			return "", os.WriteFile(args[len(args)-1], nil, 0o600)
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := captureDarwin(context.Background(), run)
			if !errors.Is(err, ErrScreenRecordingDenied) {
				t.Fatalf("err = %v, want ErrScreenRecordingDenied", err)
			}
			if !strings.Contains(err.Error(), "Screen Recording") {
				t.Errorf("error does not name the permission: %v", err)
			}
		})
	}
}

func TestCaptureDarwin_OtherFailures(t *testing.T) {
	_, err := captureDarwin(context.Background(), func(context.Context, string, []string) (string, error) {
		return "invalid option\n", errors.New("exit status 2")
	})
	if err == nil || errors.Is(err, ErrScreenRecordingDenied) || !strings.Contains(err.Error(), "invalid option") {
		t.Errorf("err = %v, want a plain failure carrying stderr", err)
	}

	_, err = captureDarwin(context.Background(), func(context.Context, string, []string) (string, error) {
		return "", context.DeadlineExceeded
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("err = %v, want a timeout", err)
	}
}

type fakeFileInfo struct {
	os.FileInfo
	mode os.FileMode
}

func (f fakeFileInfo) Mode() os.FileMode { return f.mode }

func TestDiagnoseDarwinDesktop(t *testing.T) {
	err := diagnoseDarwinDesktop(func(string) (os.FileInfo, error) { return nil, os.ErrNotExist })
	var re *VNCReadinessError
	if !errors.As(err, &re) || re.Reason != ReasonNoScreenTools {
		t.Errorf("missing tool: err = %v, want %s", err, ReasonNoScreenTools)
	}
	err = diagnoseDarwinDesktop(func(string) (os.FileInfo, error) { return fakeFileInfo{mode: os.ModeDir}, nil })
	if !errors.As(err, &re) || re.Reason != ReasonNoScreenTools {
		t.Errorf("non-regular file: err = %v, want %s", err, ReasonNoScreenTools)
	}
	var seen string
	err = diagnoseDarwinDesktop(func(p string) (os.FileInfo, error) { seen = p; return fakeFileInfo{mode: 0o755}, nil })
	if err != nil || seen != "/usr/sbin/screencapture" {
		t.Errorf("present tool: err = %v, path = %q", err, seen)
	}
}

func TestMacInputErrorNamesAccessibility(t *testing.T) {
	if !strings.Contains(errMacInputUnavailable.Error(), "Accessibility") {
		t.Errorf("error does not name Accessibility: %v", errMacInputUnavailable)
	}
}
