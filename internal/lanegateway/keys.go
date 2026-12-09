package lanegateway

import (
	"errors"

	"github.com/aceteam-ai/citadel-cli/internal/laneenroll"
)

// ErrNoKey means the lane has no usable sealed credential.
var ErrNoKey = errors.New("no sealed lane credential")

// KeySource resolves a profile's credential reference to the real lane key.
type KeySource interface {
	// LaneKey returns a fresh copy of the key; the caller zeroes it.
	LaneKey(ref string) ([]byte, error)
	// Paths are what must be out of the harness's reach (see Check).
	Paths() []string
}

// SealedKeys reads the lane key from the node's sealed lane credential store
// (internal/laneenroll). The key is entered there by the enrollment flow; this
// side only reads it, and only inside the runner.
type SealedKeys struct{ Store laneenroll.FileStore }

func (s SealedKeys) LaneKey(ref string) ([]byte, error) {
	g, err := s.Store.Load(ref)
	if err != nil || len(g.Credential) == 0 {
		return nil, ErrNoKey
	}
	return g.Credential, nil
}

func (s SealedKeys) Paths() []string { return s.Store.StatePaths() }
