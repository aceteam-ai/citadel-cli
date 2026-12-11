package doctext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"time"
)

// ChildArg is the hidden first argument that turns the citadel binary into the
// PDF extraction child. The binary's main calls RunChildIfRequested before
// anything else, so no startup hook (update check, network, config) runs.
const ChildArg = "__doctext-extract"

// Child exit codes. Go itself exits 2 on an unrecovered panic, so these avoid it.
const (
	exitNoText    = 10
	exitMalformed = 11
	exitMemory    = 12
	exitUsage     = 13
)

// ChildMemoryCeiling is the heap size at which the child exits on its own. The
// child also sets a soft Go memory limit below it so the collector works hard
// before the ceiling is reached. It is a portable backstop; the address-space
// limit in child_limits_*.go and the Windows job limit cover a single huge
// allocation that lands between two polls of the guard.
const ChildMemoryCeiling = 384 << 20

// childAddressLimit is the hard data-segment (Linux, macOS) or per-process
// (Windows job object) memory limit for the child. It is deliberately above the
// heap ceiling: Go reserves address space beyond live heap.
const childAddressLimit = 1 << 30

// RunChildIfRequested runs the extraction child and exits when the process was
// started as one; otherwise it returns immediately. Call it first in main (and
// in the TestMain of any package whose tests extract PDFs).
func RunChildIfRequested() {
	if len(os.Args) == 6 && os.Args[1] == ChildArg {
		os.Exit(runChild(os.Args[2:], os.Stdout, os.Stderr))
	}
}

// runChild extracts args = {kind, path, maxText, maxPages} and writes one
// header byte ('1' when truncated, else '0') followed by the text to stdout.
func runChild(args []string, stdout, stderr io.Writer) (code int) {
	limitChildMemory()
	stopGuard := startMemoryGuard(ChildMemoryCeiling, func() { os.Exit(exitMemory) })
	defer stopGuard()
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(stderr, "parser panic: %v", r)
			code = exitMalformed
		}
	}()

	if Kind(args[0]) != KindPDF {
		fmt.Fprint(stderr, "unsupported kind")
		return exitUsage
	}
	maxText, err1 := strconv.Atoi(args[2])
	maxPages, err2 := strconv.Atoi(args[3])
	if err1 != nil || err2 != nil || maxText <= 0 || maxPages <= 0 {
		fmt.Fprint(stderr, "bad limits")
		return exitUsage
	}
	f, err := os.Open(args[1])
	if err != nil {
		fmt.Fprint(stderr, "open failed")
		return exitUsage
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		fmt.Fprint(stderr, "not a regular file")
		return exitUsage
	}
	res, err := extractPDF(context.Background(), f, st.Size(), Limits{MaxTextBytes: maxText, MaxPages: maxPages})
	switch {
	case errors.Is(err, ErrNoText):
		return exitNoText
	case err != nil:
		fmt.Fprint(stderr, err.Error())
		return exitMalformed
	}
	header := byte('0')
	if res.Truncated {
		header = '1'
	}
	if _, err := stdout.Write(append([]byte{header}, res.Text...)); err != nil {
		return exitUsage
	}
	return 0
}

// limitChildMemory applies the per-OS hard limit and the soft Go limit. It must
// be the child's first action.
func limitChildMemory() {
	applyHardMemoryLimit(childAddressLimit)
	debug.SetMemoryLimit(ChildMemoryCeiling * 2 / 3)
}

// startMemoryGuard polls the heap and calls onExceed once it passes ceiling.
// The returned function stops the guard.
func startMemoryGuard(ceiling uint64, onExceed func()) (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-done:
				return
			case <-t.C:
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > ceiling {
					onExceed()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}
