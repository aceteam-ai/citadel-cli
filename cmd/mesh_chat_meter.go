// cmd/mesh_chat_meter.go
//
// usage.Store-backed gateway.MeshChatMeter: the record of a chat or completion
// call this node served to a verified mesh peer. internal/gateway decides WHEN a
// call is metered and refuses it if the meter cannot reserve; this adapter owns
// WHAT is stored and how it reaches the platform (the existing exactly-once usage
// outbox, drained by the `citadel work` syncer).
//
// # Why the call is refused when the store cannot take the write
//
// A served call that the platform never sees is somebody using this node's GPU
// with no record anywhere, which defeats the point of metering. Token counts are
// only known after the response, so the record is reserved (usage.Store.Reserve)
// before the engine is contacted and completed afterwards (Finalize). A failed
// reservation is a refusal; a failed finalize leaves the reservation in place, and
// a worker restart releases it as an interrupted call (ReleaseHeld) with unknown
// tokens, so the call still appears exactly once. No store at all is the same
// refusal: newUsageMeshChatMeter(nil, ...) refuses every Begin.
//
// # Receipt
//
// Only the usage record is written. A signed work receipt would need an action
// the platform verifier agrees to attest for a peer-served call with no
// dispatched job behind it; that is a follow-up, not guessed here.
package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

const (
	meshChatJobType    = "mesh_chat"
	meshChatOrigin     = "mesh_peer"
	meshChatWorkAction = "mesh_chat"
)

// errMeshChatNoStore is returned by Begin when this node has no usage store.
var errMeshChatNoStore = errors.New("usage store unavailable")

type usageMeshChatMeter struct {
	store    *usage.Store
	nodeName string
	now      func() time.Time
	newJobID func() (string, error)
	logf     func(format string, args ...any)
}

// newUsageMeshChatMeter returns the production meter. store may be nil, in which
// case every Begin fails and the gateway refuses mesh calls.
func newUsageMeshChatMeter(store *usage.Store, nodeName string) gateway.MeshChatMeter {
	return &usageMeshChatMeter{
		store:    store,
		nodeName: nodeName,
		now:      time.Now,
		newJobID: randomMeshChatJobID,
		logf:     Debug,
	}
}

// randomMeshChatJobID is random, never derived from the caller: a colliding job
// id would otherwise be dropped by the outbox dedup and hide a call.
func randomMeshChatJobID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "meshchat-" + hex.EncodeToString(b[:]), nil
}

func (m *usageMeshChatMeter) Begin(_ context.Context, c gateway.MeshChatCall) (gateway.MeshChatSpan, error) {
	if m.store == nil {
		return nil, errMeshChatNoStore
	}
	id, err := m.newJobID()
	if err != nil {
		return nil, fmt.Errorf("mesh chat job id: %w", err)
	}
	started := c.Started
	if started.IsZero() {
		started = m.now()
	}
	rec := usage.UsageRecord{
		JobID:          id,
		JobType:        meshChatJobType,
		Model:          c.Model,
		Status:         "pending",
		StartedAt:      started,
		CompletedAt:    started,
		RequestBytes:   c.RequestBytes,
		NodeID:         m.nodeName,
		Origin:         meshChatOrigin,
		WorkAction:     meshChatWorkAction,
		Units:          map[string]int64{"requests": 1},
		CallerStableID: c.Caller.StableID,
		CallerOwnerID:  c.Caller.OwnerID,
	}
	rowID, err := m.store.Reserve(rec)
	if err != nil {
		return nil, err
	}
	return &usageMeshChatSpan{meter: m, rowID: rowID, base: rec}, nil
}

type usageMeshChatSpan struct {
	meter *usageMeshChatMeter
	rowID int64
	base  usage.UsageRecord
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func (s *usageMeshChatSpan) End(res gateway.MeshChatResult) error {
	rec := s.base
	completed := res.Completed
	if completed.IsZero() {
		completed = s.meter.now()
	}
	rec.Backend = res.Engine
	rec.Status = "success"
	if !res.Success {
		rec.Status = "failed"
		rec.ErrorMessage = res.Err
	}
	rec.CompletedAt = completed
	rec.DurationMs = completed.Sub(rec.StartedAt).Milliseconds()
	if rec.DurationMs < 0 {
		rec.DurationMs = 0
	}
	rec.PromptTokens = res.PromptTokens
	rec.CompletionTokens = res.CompletionTokens
	rec.TotalTokens = res.TotalTokens
	rec.ResponseBytes = res.ResponseBytes
	rec.Units = map[string]int64{
		"requests":       1,
		"request_bytes":  rec.RequestBytes,
		"response_bytes": res.ResponseBytes,
		"usage_reported": b2i(res.UsageReported),
		"streamed":       b2i(res.Streamed),
	}
	err := s.meter.store.Finalize(s.rowID, rec)
	if err != nil {
		// One retry for a transient lock; after that the reservation stays held
		// and the next worker start releases it as an interrupted call.
		err = s.meter.store.Finalize(s.rowID, rec)
	}
	if err != nil {
		s.meter.logf("mesh chat: usage record %s left held for release at next start: %v", s.base.JobID, err)
	}
	return err
}

// releaseHeldMeshChat is the startup sweep: any reservation left held by a
// previous process becomes a visible, interrupted call. Only the single-instance
// worker calls it, so it cannot release a reservation another process is still
// serving.
func releaseHeldMeshChat(store *usage.Store, now time.Time) {
	if store == nil {
		return
	}
	n, err := store.ReleaseHeld(now)
	if err != nil {
		Debug("mesh chat: releasing held usage records failed: %v", err)
		return
	}
	if n > 0 {
		Log("released %d interrupted mesh chat usage record(s) from a previous run", n)
	}
}
