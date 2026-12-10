package housekeeping

import (
	"errors"
	"os"
	"sync"
)

var (
	ErrExclusionInput       = errors.New("housekeeping_exclusion_input_invalid")
	ErrExclusionBusy        = errors.New("housekeeping_exclusion_busy")
	ErrExclusionIO          = errors.New("housekeeping_exclusion_io_failed")
	ErrExclusionUnsupported = errors.New("housekeeping_exclusion_platform_unsupported")
)

// CooperativeLease is one process-local handle to an advisory target lock.
// All producers must acquire a shared lease before opening the target and keep
// it until their children and open handles have settled. The future executor
// must acquire an exclusive lease for the whole prune window. This package
// cannot prove that unrelated producers cooperate or that detached children
// have exited; a lease alone never authorizes deletion.
type CooperativeLease struct {
	mu       sync.Mutex
	file     *os.File
	producer bool
}

// AcquireProducerLease admits a cooperating producer for a target alias.
// The caller supplies an exclusively owned, private lock directory. The alias
// must be bound to one verified target by a future trusted caller.
func AcquireProducerLease(root *os.Root, targetID string) (*CooperativeLease, error) {
	return acquireCooperativeLease(root, targetID, false)
}

// AcquirePrunerLease excludes cooperating producers while a future executor
// revalidates and prunes. It does not establish ownership or handle absence.
func AcquirePrunerLease(root *os.Root, targetID string) (*CooperativeLease, error) {
	return acquireCooperativeLease(root, targetID, true)
}

func acquireCooperativeLease(root *os.Root, id string, exclusive bool) (*CooperativeLease, error) {
	if root == nil || !targetID.MatchString(id) {
		return nil, ErrExclusionInput
	}
	f, err := lockCooperativeTarget(root, "target-"+id+".lock", exclusive)
	if err != nil {
		return nil, err
	}
	return &CooperativeLease{file: f, producer: !exclusive}, nil
}

// ChildFile duplicates a producer lease for a child launched with exec.Cmd.ExtraFiles.
// The caller must close the returned file after Start. The child must keep its
// inherited descriptor open until its own writers and descendants have stopped.
// Closing the parent lease alone then cannot admit a pruner while that child
// still holds the shared lock. This does not make unmanaged writers safe.
func (lease *CooperativeLease) ChildFile() (*os.File, error) {
	if lease == nil {
		return nil, ErrExclusionInput
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if !lease.producer || lease.file == nil {
		return nil, ErrExclusionInput
	}
	return duplicateCooperativeLease(lease.file)
}

// Close releases this lease. It never settles a pending journal record or
// claims that a producer's descendants have stopped.
func (lease *CooperativeLease) Close() error {
	if lease == nil {
		return nil
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.file == nil {
		return nil
	}
	err := lease.file.Close()
	lease.file = nil
	if err != nil {
		return ErrExclusionIO
	}
	return nil
}
