package doctext

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRememberMapsEveryExitPath pins which outcomes a caller may remember
// against a file's hash: only what is a property of the file.
func TestRememberMapsEveryExitPath(t *testing.T) {
	type tc struct {
		name     string
		mode     string
		lim      Limits
		remember bool
		is       error
		unix     bool
	}
	cases := []tc{
		{name: "no text layer (exit 10)", mode: "exit:10", remember: true, is: ErrNoText},
		{name: "parse error (exit 11)", mode: "exit:11", remember: true, is: ErrMalformed},
		{name: "memory ceiling (exit 12)", mode: "exit:12", remember: true, is: ErrMemoryCeiling},
		{name: "usage error (exit 13)", mode: "exit:13", remember: false, is: ErrExtractorFailed},
		{name: "child's own deadline (exit 14)", mode: "exit:14", remember: false, is: ErrTimeout},
		{name: "unknown exit code", mode: "exit:1", remember: false, is: ErrExtractorFailed},
		{name: "old binary without the child entry", mode: "exit:99", remember: false, is: ErrExtractorFailed},
		{name: "parser crash (Go exit 2)", mode: "panic", remember: false, is: ErrExtractorFailed},
		{name: "killed by a signal (OOM killer)", mode: "sigkill", remember: false, is: ErrExtractorFailed, unix: true},
		{name: "parent deadline kill", mode: "hang", lim: Limits{Timeout: 300 * time.Millisecond}, remember: false, is: ErrTimeout},
		{name: "stdout overflow", mode: "overflow", lim: Limits{MaxTextBytes: 1024}, remember: false, is: ErrExtractorFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.unix && runtime.GOOS == "windows" {
				t.Skip("POSIX signals")
			}
			useFakeChild(t, c.mode, t.TempDir())
			_, err, _ := extractWithin(t, 20*time.Second, fakePDF(t), c.lim)
			if !errors.Is(err, c.is) {
				t.Fatalf("err = %v, want %v", err, c.is)
			}
			if got := Remember(err); got != c.remember {
				t.Fatalf("Remember(%v) = %v, want %v", err, got, c.remember)
			}
		})
	}

	t.Run("unstartable child", func(t *testing.T) {
		old := childCommand
		childCommand = func(string, Limits) (*exec.Cmd, error) {
			return exec.Command(filepath.Join(t.TempDir(), "missing")), nil
		}
		defer func() { childCommand = old }()
		_, err, _ := extractWithin(t, 10*time.Second, fakePDF(t), Limits{})
		if !errors.Is(err, ErrUnavailable) || Remember(err) {
			t.Fatalf("err = %v, remember = %v", err, Remember(err))
		}
	})
	t.Run("caller cancellation and plain errors", func(t *testing.T) {
		for _, err := range []error{context.Canceled, context.DeadlineExceeded, ErrTooLarge, errors.New("x"), nil} {
			if Remember(err) {
				t.Errorf("Remember(%v) = true", err)
			}
		}
	})
}

// A child that exits on its own deadline beats the parent's kill: the child is
// a backstop that does not depend on the worker still being alive.
func TestChildExitsOnItsOwnDeadline(t *testing.T) {
	useFakeChild(t, "deadline", t.TempDir())
	_, err, took := extractWithin(t, 15*time.Second, fakePDF(t), Limits{Timeout: 10 * time.Second})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if took > 5*time.Second {
		t.Fatalf("took %v: the child did not exit by itself", took)
	}
}

// A binary started as a child that never calls RunChildIfRequested must fail
// loudly with a hint, not run as if it were the extractor.
func TestChildWithoutTheHookFailsLoudly(t *testing.T) {
	old := childCommand
	childCommand = func(path string, lim Limits) (*exec.Cmd, error) {
		cmd := exec.Command(os.Args[0], ChildArg, string(KindPDF), path, "1000", "10", "10000")
		cmd.Env = []string{childEnvMarker + "=1", "DOCTEXT_FAKE_CHILD=nohook"}
		return cmd, nil
	}
	defer func() { childCommand = old }()
	_, err, _ := extractWithin(t, 30*time.Second, fakePDF(t), Limits{Timeout: 20 * time.Second})
	if !errors.Is(err, ErrExtractorFailed) || !strings.Contains(err.Error(), "RunChildIfRequested") {
		t.Fatalf("err = %v, want a failure naming RunChildIfRequested", err)
	}
	if Remember(err) {
		t.Fatal("a mis-wired binary must not be remembered as a bad file")
	}
}

func TestChildInvocationRequiresTheMarker(t *testing.T) {
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = []string{"x", ChildArg, "pdf", "/p", "1", "1", strconv.Itoa(1)}
	t.Setenv(childEnvMarker, "")
	if isChildInvocation() {
		t.Fatal("arguments alone must not make a process an extraction child")
	}
	t.Setenv(childEnvMarker, "1")
	if !isChildInvocation() {
		t.Fatal("marker plus arguments is a child invocation")
	}
}

func TestSelfExeIsTheRunningImageOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip()
	}
	if p, err := selfExe(); err != nil || p != "/proc/self/exe" {
		t.Fatalf("selfExe = %q, %v", p, err)
	}
}
