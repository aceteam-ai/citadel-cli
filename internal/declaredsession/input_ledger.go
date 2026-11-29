package declaredsession

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

const inputHistorySize = 64

var errInputLedger = errors.New("declared session input accounting unavailable")

// inputMetadata contains no input text. Controller identifies a local holder
// connection, not an attested human or remote principal. The keyed digest uses
// a per-generation ephemeral key, not a reusable short-input fingerprint.
type inputMetadata struct {
	Sequence   uint64      `json:"sequence"`
	At         time.Time   `json:"at"`
	Controller string      `json:"controller"`
	Length     int         `json:"length"`
	Digest     string      `json:"digest"`
	Origin     inputOrigin `json:"origin"`
}

// inputOrigin is holder-derived metadata, never a client-provided human claim.
// PeerPID is the connection's kernel credential at admission, not a live PID
// ownership proof. It cannot authorize a process action or a future wake.
type inputOrigin struct {
	Source     string `json:"source"`
	PeerPID    int    `json:"peer_pid,omitempty"`
	Epoch      uint64 `json:"epoch,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
}

func (o inputOrigin) valid() bool {
	return (o.Source == "unknown" && o.PeerPID == 0) || (o.Source == "local_peer" && o.PeerPID > 0 && o.Epoch != 0 && o.Generation != 0)
}

// inputLedger is actor-owned and independent of the VT renderer's lifetime.
// Its history records bounded input intents, not proof of terminal delivery.
type inputLedger struct {
	key          [32]byte
	history      []inputMetadata
	deliveries   []inputDelivery
	lastDelivery uint64
	sequence     uint64
	inputBytes   uint64
	lastInput    time.Time
	draftSince   time.Time
	failed       bool
	closed       bool
}

func freshInputLedger() (*inputLedger, error) {
	var key [32]byte
	defer clear(key[:])
	if _, err := rand.Read(key[:]); err != nil {
		return nil, errInputLedger
	}
	return newInputLedger(key)
}

func newInputLedger(key [32]byte) (*inputLedger, error) {
	if key == [32]byte{} {
		return nil, errInputLedger
	}
	return &inputLedger{key: key}, nil
}

func (*inputLedger) String() string   { return "declared session input ledger" }
func (*inputLedger) GoString() string { return "declared session input ledger" }

func (l *inputLedger) close() {
	if l == nil || l.closed {
		return
	}
	l.closed = true
	clear(l.key[:])
	clear(l.history)
	clear(l.deliveries)
	l.history = nil
	l.deliveries, l.lastDelivery = nil, 0
	l.sequence, l.inputBytes = 0, 0
	l.lastInput, l.draftSince = time.Time{}, time.Time{}
}

func (l *inputLedger) input(at time.Time, controller string, data []byte) (inputMetadata, error) {
	return l.inputFrom(at, controller, inputOrigin{Source: "unknown"}, data)
}

func (l *inputLedger) inputFrom(at time.Time, controller string, origin inputOrigin, data []byte) (inputMetadata, error) {
	event, err := l.prepare(at, controller, origin, data)
	if err != nil {
		return inputMetadata{}, err
	}
	l.remember(event)
	return event, nil
}

// prepare does not advance accounting. The holder must first persist this
// exact intent, then remember it, then permit the terminal queue effect.
func (l *inputLedger) prepare(at time.Time, controller string, origin inputOrigin, data []byte) (inputMetadata, error) {
	if l == nil || l.closed || l.failed || l.key == [32]byte{} || !origin.valid() || at.IsZero() || at.Before(l.lastInput) || len(data) == 0 || len(data) > maxInputBytes || len(controller) != 32 || l.sequence == ^uint64(0) || ^uint64(0)-l.inputBytes < uint64(len(data)) {
		if l != nil {
			l.failed = true
		}
		return inputMetadata{}, errInputLedger
	}
	for _, ch := range controller {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			l.failed = true
			return inputMetadata{}, errInputLedger
		}
	}
	mac := hmac.New(sha256.New, l.key[:])
	_, _ = mac.Write(data)
	return inputMetadata{Sequence: l.sequence + 1, At: at.UTC(), Controller: controller, Length: len(data), Digest: "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil)), Origin: origin}, nil
}

// remember is actor-only and consumes the metadata just prepared by this
// ledger. An intent remains uncertain even if subsequent enqueue/delivery fails.
func (l *inputLedger) remember(event inputMetadata) {
	l.sequence = event.Sequence
	l.inputBytes += uint64(event.Length)
	l.lastInput = event.At
	if l.draftSince.IsZero() {
		l.draftSince = l.lastInput
	}
	if len(l.history) == inputHistorySize {
		copy(l.history, l.history[1:])
		l.history[len(l.history)-1] = event
	} else {
		l.history = append(l.history, event)
	}
}

func (l *inputLedger) observation() screenObservation {
	result := screenObservation{InputState: "unknown"}
	if l != nil && !l.closed && !l.failed {
		result.LastControllerInput, result.UnconfirmedInputBytes = l.lastInput, l.inputBytes
		result.DraftSince = l.draftSince
	}
	return result
}
