package platform

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

const cobrowseActionResultLimit = 32

// CobrowseActionReplayV1 advertises session-scoped replay for click and scripted writes.
const CobrowseActionReplayV1 = "action_result_replay_v1"

type cobrowseActionResult struct {
	fingerprint [32]byte // Hash only; never retain typed text or file bytes.
	done        chan struct{}
	result      []byte
	err         error
}

// ValidCobrowseActionID bounds the wire key and keeps it safe in diagnostics.
func ValidCobrowseActionID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// RunActionOnce executes one session action, or replays the same terminal
// result. Concurrent duplicates wait for the first action; conflicting payloads
// refuse before any effect. Only a hash of the payload is retained.
func (m *CobrowseSessionManager) RunActionOnce(id, actionID string, payload map[string]string, action func() ([]byte, error)) ([]byte, error) {
	if !ValidCobrowseActionID(actionID) {
		return nil, fmt.Errorf("invalid action_id")
	}
	s, err := m.sessionForAction(id)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.Sum256(encoded)
	s.replayMu.Lock()
	if existing := s.replay[actionID]; existing != nil {
		s.replayMu.Unlock()
		if existing.fingerprint != fingerprint {
			return nil, fmt.Errorf("action_id payload conflict")
		}
		<-existing.done
		return existing.result, existing.err
	}
	if s.replay == nil {
		s.replay = make(map[string]*cobrowseActionResult)
	}
	for len(s.replay) >= cobrowseActionResultLimit {
		removed := false
		for i, oldest := range s.replayOrder {
			entry := s.replay[oldest]
			select {
			case <-entry.done:
				delete(s.replay, oldest)
				s.replayOrder = append(s.replayOrder[:i], s.replayOrder[i+1:]...)
				removed = true
			default:
			}
			if removed {
				break
			}
		}
		if !removed {
			s.replayMu.Unlock()
			return nil, fmt.Errorf("action result cache busy")
		}
	}
	entry := &cobrowseActionResult{fingerprint: fingerprint, done: make(chan struct{})}
	s.replay[actionID] = entry
	s.replayOrder = append(s.replayOrder, actionID)
	s.replayMu.Unlock()

	result, actionErr := action()
	s.replayMu.Lock()
	entry.result, entry.err = result, actionErr
	close(entry.done)
	s.replayMu.Unlock()
	return result, actionErr
}

// ActionResult reads one cached result from the exact active session. Missing
// and evicted ids are deliberately indistinguishable.
func (m *CobrowseSessionManager) ActionResult(id, actionID string) (result []byte, actionErr error, found, pending bool, err error) {
	if !ValidCobrowseActionID(actionID) {
		return nil, nil, false, false, fmt.Errorf("invalid action_id")
	}
	s, err := m.sessionForAction(id)
	if err != nil {
		return nil, nil, false, false, err
	}
	s.replayMu.Lock()
	entry := s.replay[actionID]
	s.replayMu.Unlock()
	if entry == nil {
		return nil, nil, false, false, nil
	}
	select {
	case <-entry.done:
		return entry.result, entry.err, true, false, nil
	default:
		return nil, nil, true, true, nil
	}
}
