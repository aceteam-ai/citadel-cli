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
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

// fakeChild is the body of a substitute extraction child. Each mode simulates
// one way a real child can misbehave.
func fakeChild(mode string) int {
	if n, ok := strings.CutPrefix(mode, "exit:"); ok {
		code, _ := strconv.Atoi(n)
		if code == exitMalformed {
			os.Stderr.WriteString("PDF: simulated parse error")
		}
		return code
	}
	if code, ok := platformFakeChild(mode); ok {
		return code
	}
	switch mode {
	case "nohook":
		// A binary started as a child that never calls RunChildIfRequested:
		// init's watchdog must end it. The suite must not run.
		time.Sleep(time.Hour)
	case "deadline":
		armChildDeadline(50 * time.Millisecond)
		time.Sleep(time.Hour)
	case "ok":
		os.Stdout.WriteString("0hello from the child")
		return 0
	case "hang":
		time.Sleep(time.Hour)
	case "exit1":
		return 1
	case "panic":
		panic("simulated parser crash") // Go exits 2
	case "overflow":
		chunk := make([]byte, 1<<20)
		for i := 0; i < 8; i++ {
			os.Stdout.Write(chunk)
		}
		time.Sleep(time.Hour)
	case "oom-guard":
		// Only the heap guard is armed: it must end this process before the
		// allocation loop finishes.
		startMemoryGuard(ChildMemoryCeiling, func() { os.Exit(exitMemory) })
		var keep [][]byte
		for i := 0; i < 1500; i++ {
			b := make([]byte, 1<<20)
			for j := 0; j < len(b); j += 4096 {
				b[j] = 1
			}
			keep = append(keep, b)
			time.Sleep(2 * time.Millisecond)
		}
		_ = keep
		os.Stdout.WriteString("0survived")
		return 0
	case "oom-rlimit":
		// Only the hard limit is armed: one huge allocation must fail.
		applyHardMemoryLimit(childAddressLimit)
		b := make([]byte, 3<<30)
		b[len(b)-1] = 1
		os.Stdout.WriteString("0survived")
		return 0
	case "exclusive":
		lock := filepath.Join(os.Getenv("DOCTEXT_FAKE_DIR"), "running")
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return 1 // another child is running at the same time
		}
		f.Close()
		time.Sleep(300 * time.Millisecond)
		os.Remove(lock)
		os.Stdout.WriteString("0done")
		return 0
	}
	return 99
}

// useFakeChild routes extraction to the fake child and records the started
// command so a test can check it was reaped.
func useFakeChild(t *testing.T, mode, dir string) *struct {
	mu   sync.Mutex
	cmds []*exec.Cmd
} {
	t.Helper()
	rec := &struct {
		mu   sync.Mutex
		cmds []*exec.Cmd
	}{}
	old := childCommand
	childCommand = func(string, Limits) (*exec.Cmd, error) {
		cmd := exec.Command(os.Args[0])
		cmd.Env = []string{"DOCTEXT_FAKE_CHILD=" + mode, "DOCTEXT_FAKE_DIR=" + dir}
		rec.mu.Lock()
		rec.cmds = append(rec.cmds, cmd)
		rec.mu.Unlock()
		return cmd, nil
	}
	t.Cleanup(func() { childCommand = old })
	return rec
}

// extractWithin runs Extract and fails the test if it has not returned within
// max, which is how a missing deadline or kill shows up.
func extractWithin(t *testing.T, max time.Duration, path string, lim Limits) (Result, error, time.Duration) {
	t.Helper()
	type out struct {
		res Result
		err error
	}
	ch := make(chan out, 1)
	start := time.Now()
	go func() {
		r, e := Extract(context.Background(), path, KindPDF, lim)
		ch <- out{r, e}
	}()
	select {
	case o := <-ch:
		return o.res, o.err, time.Since(start)
	case <-time.After(max):
		t.Fatalf("Extract did not return within %v", max)
		return Result{}, nil, 0
	}
}

func fakePDF(t *testing.T) string {
	return write(t, "a.pdf", doctexttest.PDF("placeholder"))
}

func TestFakeChildSuccess(t *testing.T) {
	useFakeChild(t, "ok", t.TempDir())
	res, err, _ := extractWithin(t, 20*time.Second, fakePDF(t), Limits{})
	if err != nil || res.Text != "hello from the child" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestHungChildIsKilledAtTheDeadline(t *testing.T) {
	rec := useFakeChild(t, "hang", t.TempDir())
	_, err, took := extractWithin(t, 15*time.Second, fakePDF(t), Limits{Timeout: 300 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if took > 10*time.Second {
		t.Fatalf("took %v", took)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.cmds) != 1 || rec.cmds[0].ProcessState == nil {
		t.Fatal("the child was not killed and reaped before Extract returned")
	}
}

func TestParentCancellationKillsTheChild(t *testing.T) {
	rec := useFakeChild(t, "hang", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	done := make(chan error, 1)
	go func() { _, err := Extract(ctx, fakePDF(t), KindPDF, Limits{}); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cancellation did not stop the child")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.cmds[0].ProcessState == nil {
		t.Fatal("child not reaped")
	}
}

func TestCrashedChildIsAFailureNotAPanic(t *testing.T) {
	for _, mode := range []string{"exit1", "panic"} {
		useFakeChild(t, mode, t.TempDir())
		_, err, _ := extractWithin(t, 20*time.Second, fakePDF(t), Limits{})
		if !errors.Is(err, ErrExtractorFailed) {
			t.Errorf("%s: err = %v, want ErrExtractorFailed", mode, err)
		}
	}
}

func TestChildOutputOverflowIsKilled(t *testing.T) {
	rec := useFakeChild(t, "overflow", t.TempDir())
	_, err, _ := extractWithin(t, 15*time.Second, fakePDF(t), Limits{MaxTextBytes: 1024})
	if !errors.Is(err, ErrExtractorFailed) || !strings.Contains(err.Error(), "output cap") {
		t.Fatalf("err = %v, want an output-cap failure", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.cmds[0].ProcessState == nil {
		t.Fatal("overflowing child was not killed and reaped")
	}
}

func TestChildHeapGuardEndsARunawayChild(t *testing.T) {
	useFakeChild(t, "oom-guard", t.TempDir())
	_, err, _ := extractWithin(t, 60*time.Second, fakePDF(t), Limits{Timeout: 50 * time.Second})
	if !errors.Is(err, ErrExtractorFailed) || !strings.Contains(err.Error(), "memory ceiling") {
		t.Fatalf("err = %v, want a memory-ceiling failure", err)
	}
}

func TestChildHardLimitStopsOneHugeAllocation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("RLIMIT_DATA is only reliably enforced on Linux")
	}
	useFakeChild(t, "oom-rlimit", t.TempDir())
	_, err, _ := extractWithin(t, 60*time.Second, fakePDF(t), Limits{Timeout: 50 * time.Second})
	if !errors.Is(err, ErrExtractorFailed) {
		t.Fatalf("err = %v, want ErrExtractorFailed", err)
	}
}

func TestOnlyOneChildRunsAtATime(t *testing.T) {
	useFakeChild(t, "exclusive", t.TempDir())
	p := fakePDF(t)
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = Extract(context.Background(), p, KindPDF, Limits{})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("extraction %d: %v (two children ran at once?)", i, err)
		}
	}
}

func TestUnstartableChildIsUnavailableNotACorruptFile(t *testing.T) {
	old := childCommand
	childCommand = func(string, Limits) (*exec.Cmd, error) {
		return exec.Command(filepath.Join(t.TempDir(), "no-such-binary")), nil
	}
	defer func() { childCommand = old }()
	_, err, _ := extractWithin(t, 10*time.Second, fakePDF(t), Limits{})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

// TestPDFInflateBombIsBounded runs the real child on a small PDF whose content
// stream inflates to 64 MiB in one string (the measured case that took the
// in-process parser to hundreds of MiB). The worker must stay small and the
// result must be bounded: either a failure or a capped text.
func TestPDFInflateBombIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates in a child process")
	}
	data := doctexttest.PDFBomb(64 << 20)
	if len(data) > 200<<10 {
		t.Fatalf("fixture is %d bytes, want a small file", len(data))
	}
	p := write(t, "bomb.pdf", data)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res, err, _ := extractWithin(t, 60*time.Second, p, Limits{Timeout: 50 * time.Second})
	runtime.ReadMemStats(&after)
	if runtime.GOOS == "linux" && !errors.Is(err, ErrExtractorFailed) {
		t.Fatalf("err = %v, want the child to be stopped by its memory ceiling", err)
	}
	if err == nil && len(res.Text) > DefaultMaxTextBytes {
		t.Fatalf("text not bounded: %d bytes", len(res.Text))
	}
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 64<<20 {
		t.Fatalf("worker heap grew by %d MiB", grew>>20)
	}
	t.Logf("bomb outcome: err=%v text=%d bytes", err, len(res.Text))
}
