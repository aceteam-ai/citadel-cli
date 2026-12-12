package declaredsession

import (
	"context"
	"errors"
	"time"
)

const terminalReadSlice = 50 * time.Millisecond

// terminalOutput orders completed reads and applied resize markers on the
// actor's existing bounded output channel. The gate is cancellable: console
// backpressure must not strand controller-transfer barriers or cleanup.
type terminalOutput struct {
	child      holderChild
	generation uint64
	parts      chan<- outputPart
	gate       chan struct{}
}

func newTerminalOutput(child holderChild, generation uint64, parts chan<- outputPart) *terminalOutput {
	o := &terminalOutput{child: child, generation: generation, parts: parts, gate: make(chan struct{}, 1)}
	o.gate <- struct{}{}
	return o
}

func (o *terminalOutput) acquire(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-o.gate:
		if ctx.Err() != nil {
			o.release()
			return false
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (o *terminalOutput) release() { o.gate <- struct{}{} }

func (o *terminalOutput) read(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	buffer := make([]byte, outputChunkSize)
	for o.acquire(ctx) {
		readCtx, cancel := context.WithTimeout(ctx, terminalReadSlice)
		n, err := o.child.Read(readCtx, buffer)
		cancel()
		if n < 0 || n > len(buffer) {
			n, err = 0, errChildIO
		}
		if ctx.Err() != nil {
			o.release()
			return
		}
		// Only an explicit adapter deadline is a polling boundary. EOF and
		// arbitrary errors are never reclassified from wall-clock coincidence.
		if errors.Is(err, context.DeadlineExceeded) {
			err = nil
		}
		if n != 0 || err != nil {
			select {
			case o.parts <- outputPart{generation: o.generation, data: buffer[:n], err: err}:
			case <-ctx.Done():
				o.release()
				return
			}
		}
		o.release()
		if err != nil {
			return
		}
		if n != 0 {
			// The queued slice owns the old buffer. Idle polls reuse their
			// untouched buffer instead of allocating a chunk every 50 ms.
			buffer = make([]byte, outputChunkSize)
		} else {
			// Also bound an injected adapter's zero/nil poll retry rate.
			retry := time.NewTimer(time.Millisecond)
			select {
			case <-ctx.Done():
			case <-retry.C:
			}
			retry.Stop()
		}
	}
}
