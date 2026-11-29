package declaredsession

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"
)

var errChildIO = errors.New("declared session terminal unavailable")

// A child is retained until cleanup has proved the group/scope and Reap has
// consumed the exact exec.Cmd once. EOF alone never means process exit.
type holderChild interface {
	Identity() ProcessIdentity
	Read(context.Context, []byte) (int, error)
	Write(context.Context, []byte) (int, error)
	Resize(uint16, uint16) error
	Repaint() error
	Exited() <-chan struct{}
	SignalGroup(int) error
	Reap() (Exit, error)
	Close() error
}

type inputOperation struct {
	sequence uint64 // nonzero only after durable input intent admission
	resizeID uint64 // holder-local serial, separate from input accounting
	epoch    uint64
	data     []byte
	cols     uint16
	rows     uint16
	until    time.Time
	// A barrier follows revocation and all older operations. Its acknowledgement
	// is the point at which a new controller can be granted authority.
	barrier chan struct{}
}

type terminalIO struct {
	child        holderChild
	epoch        atomic.Uint64
	queue        chan inputOperation
	done         chan struct{}
	cancel       context.CancelFunc
	generation   uint64
	results      chan inputDelivery
	deliveryLost atomic.Bool
	resizes      chan resizeDelivery
	resizeLost   atomic.Bool
}

func newTerminalIO(ctx context.Context, child holderChild, generation uint64) *terminalIO {
	ctx, cancel := context.WithCancel(ctx)
	t := &terminalIO{child: child, queue: make(chan inputOperation, viewerQueueSize), done: make(chan struct{}), cancel: cancel, generation: generation, results: make(chan inputDelivery, inputHistorySize), resizes: make(chan resizeDelivery, viewerQueueSize)}
	go t.run(ctx)
	return t
}

func (t *terminalIO) run(ctx context.Context) {
	defer close(t.done)
	for {
		select {
		case <-ctx.Done():
			return
		case op := <-t.queue:
			if op.barrier != nil {
				close(op.barrier)
				continue
			}
			if len(op.data) == 0 {
				// Resize runs in this same serial worker. A takeover cannot be
				// granted until its following barrier has passed this operation.
				t.applyResize(ctx, op)
				continue
			}
			t.writeInput(ctx, op)
		}
	}
}

func (t *terminalIO) inputStopReason(ctx context.Context, op inputOperation) string {
	if errors.Is(ctx.Err(), context.Canceled) {
		return "cancelled"
	}
	if ctx.Err() != nil || time.Now().After(op.until) {
		return "expired"
	}
	if op.epoch != t.epoch.Load() {
		return "revoked"
	}
	return ""
}

func (t *terminalIO) writeInput(ctx context.Context, op inputOperation) {
	writeCtx, cancel := context.WithDeadline(ctx, op.until)
	defer cancel()
	result := inputDelivery{Sequence: op.sequence, Epoch: op.epoch, Generation: t.generation, Length: len(op.data), Outcome: "applied"}
	for result.Written < len(op.data) {
		if reason := t.inputStopReason(writeCtx, op); reason != "" {
			result.Outcome = reason
			break
		}
		// One native syscall/poll slice per iteration. Check revocation before
		// every subsequent write, and never spin on zero progress or trust an
		// invalid adapter byte count. No error text crosses the metadata boundary.
		remaining := op.data[result.Written:]
		n, err := t.child.Write(writeCtx, remaining)
		if n < 0 || n > len(remaining) {
			result.Outcome = "write_failed"
			break
		}
		result.Written += n
		if err != nil {
			result.Outcome = t.inputStopReason(writeCtx, op)
			if result.Outcome == "" {
				result.Outcome = "write_failed"
			}
			break
		}
		if n == 0 {
			// The native poll adapter returns zero/nil to request an epoch
			// recheck before retry. Preserve that contract without busy-spinning
			// if an adapter repeatedly makes no progress. Cancellation interrupts
			// this wait; authority/deadline are checked again at the loop head.
			retry := time.NewTimer(time.Millisecond)
			select {
			case <-writeCtx.Done():
			case <-retry.C:
			}
			retry.Stop()
		}
	}
	if op.sequence == 0 {
		return // Legacy synthetic/control operations have no audited intent.
	}
	result.At = time.Now().UTC()
	select {
	case t.results <- result:
	default:
		// Never strand a takeover barrier or cleanup join behind an actor that
		// is backpressured on storage. Loss holds this generation unavailable.
		t.deliveryLost.Store(true)
	}
}

func (t *terminalIO) enqueue(op inputOperation) bool {
	if op.sequence != 0 && t.deliveryLost.Load() {
		return false
	}
	if op.barrier == nil {
		op.until = time.Now().Add(operationWait)
	}
	select {
	case t.queue <- op:
		return true
	default:
		return false
	}
}

func (t *terminalIO) stop() {
	t.cancel()
	<-t.done // join BEFORE closing/reusing the captured PTY descriptor
}

type outputPart struct {
	generation uint64
	data       []byte
	err        error
}

func readTerminal(ctx context.Context, child holderChild, generation uint64, parts chan<- outputPart, done chan<- struct{}) {
	defer close(done)
	for {
		buffer := make([]byte, outputChunkSize)
		n, err := child.Read(ctx, buffer)
		if n > 0 {
			select {
			case parts <- outputPart{generation: generation, data: buffer[:n]}:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			select {
			case parts <- outputPart{generation: generation, err: err}:
			case <-ctx.Done():
			}
			return
		}
	}
}

func waitClosed(ctx context.Context, closed <-chan struct{}, limit time.Duration) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		return errChildIO
	case <-timer.C:
		return errChildIO
	}
}

func isTerminalEOF(err error) bool { return errors.Is(err, io.EOF) }
