package cobrowsestream

import (
	"context"
	"sort"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// managerSession adapts the #793 CobrowseSessionManager to the Session interface
// this server needs, using only the manager's EXISTING exported API so the
// manager file needs no edits. AttachTarget is derived from SessionStatus; the
// attach/detach state hooks the manager left for #794 are wired straight through.
type managerSession struct {
	m *platform.CobrowseSessionManager
}

// NewManagerSession returns a Session backed by the process-wide co-browse
// session manager. This is the production binding used by `citadel work`.
func NewManagerSession() Session {
	return NewManagerSessionFrom(platform.GetCobrowseSessionManager())
}

// NewManagerSessionFrom wraps a specific manager (e.g. an isolated one in tests).
//
// Page tracking (TargetSession) is offered only when the manager has it enabled
// (local or new remote sessions). A manager without it yields the
// plain Session: no targets frames, no page switching, the first page streamed.
func NewManagerSessionFrom(m *platform.CobrowseSessionManager) Session {
	if m != nil && m.TargetsEnabled() {
		return targetManagerSession{managerSession{m: m}}
	}
	// File attach is offered only by a manager that was given a Files
	// permission source and does not track pages (the node-wide manager).
	if m != nil && m.HumanFileAttachSupported() {
		return fileAttachManagerSession{managerSession{m: m}}
	}
	return managerSession{m: m}
}

type targetManagerSession struct{ managerSession }

// FileChooser reports a bound, read-only offer while the agent drives.
func (s targetManagerSession) FileChooser(id string) (FileChooserMessage, bool) {
	o, ok := s.m.AIFileChooserOffer(id)
	if !ok {
		return FileChooserMessage{}, false
	}
	return FileChooserMessage{Type: FileChooserType, Pending: true,
		BackendNodeID: o.BackendNodeID, ChooserID: o.ChooserID, TargetID: o.TargetID,
		FrameURL: o.FrameURL, FrameOrigin: o.FrameOrigin, Multiple: o.Multiple,
		Staged: []StagedFileInfo{}}, true
}

func (s targetManagerSession) TracksTargets(id string) bool { return s.m.SessionTargetsEnabled(id) }

// AttachTarget returns the session's CDP debug port when it is attachable: it
// must be known, have a debug port, and be in a running/attached state (not
// still launching, and not exited/crashed).
func (s managerSession) AttachTarget(id string) (int, bool) {
	st, ok := s.m.SessionStatus(id)
	if !ok || st.DebugPort == 0 {
		return 0, false
	}
	if st.State != platform.SessionRunning && st.State != platform.SessionAttached {
		return 0, false
	}
	return st.DebugPort, true
}

// DecideHeldEffect implements EffectDecisionSession for every manager wrapper.
// The manager refuses unless a viewer is attached and the effect is held.
func (s managerSession) DecideHeldEffect(id, effectID string, allow bool) string {
	return platform.EffectDecisionFailureReason(s.m.HumanDecideEffect(id, effectID, allow))
}

// HeldEffectApprovals implements EffectApprovalSession for every manager
// wrapper. The manager answers only while a viewer is attached.
func (s managerSession) HeldEffectApprovals(id string) ([]effectguard.Approval, bool) {
	return s.m.HeldEffectApprovals(id)
}

// HeldEffects exposes the attached-viewer projection, never paused request
// bytes. The manager returns no preview after detachment or guard loss.
func (s managerSession) HeldEffects(id string) HeldEffectMessage {
	msg := HeldEffectMessage{Type: HeldEffectType, Effects: []effectguard.ViewerHeldRequest{}}
	effects, ok := s.m.ViewerHeldEffects(id)
	if !ok {
		return msg
	}
	msg.Active = true
	msg.Effects = append(msg.Effects, effects...)
	sort.Slice(msg.Effects, func(i, j int) bool { return msg.Effects[i].EffectID < msg.Effects[j].EffectID })
	return msg
}

func (s managerSession) MarkAttached(id string) bool { return s.m.MarkAttached(id) }
func (s managerSession) MarkDetached(id string) bool { return s.m.MarkDetached(id) }
func (s managerSession) StageFile(id, name string, data []byte) (platform.StagedFile, error) {
	return s.m.StageFile(id, name, data)
}
func (s managerSession) CanStageFile(id string) bool      { return s.m.CanStageFile(id) }
func (s managerSession) ViewerHasControl(id string) bool  { return s.m.ViewerHasControl(id) }
func (s managerSession) PauseRecordingForInput(id string) { s.m.PauseRecordingForInput(id) }

// LastActionAt implements SessionActivity. The manager records when the agent
// last ran an action on the session, so every wrapper (target, file attach and
// plain) inherits the signal through embedded managerSession.
func (s managerSession) LastActionAt(id string) (time.Time, bool) { return s.m.LastActionAt(id) }

// Targets implements TargetSession.
func (s targetManagerSession) Targets(id string) (TargetSnapshot, error) {
	t, err := s.m.Targets(id)
	if err != nil {
		return TargetSnapshot{}, err
	}
	snap := TargetSnapshot{Active: t.Active, ActiveWebSocketURL: t.ActiveWebSocketURL}
	for _, tg := range t.Targets {
		snap.Targets = append(snap.Targets, TargetInfo{ID: tg.ID, Title: tg.Title, URL: tg.URL, Active: tg.Active, Refused: tg.Refused, OpenedBy: tg.OpenedBy})
	}
	return snap, nil
}

func (s targetManagerSession) SwitchTarget(id, target string) error {
	return s.m.SwitchTarget(id, target)
}
func (s targetManagerSession) CloseTarget(id, target string) error {
	return s.m.CloseTarget(id, target)
}

type fileAttachManagerSession struct{ managerSession }

// FileChooser implements FileAttachSession.
func (s fileAttachManagerSession) FileChooser(id string) (FileChooserMessage, bool) {
	o, ok := s.m.HumanFileAttachOffer(id)
	if !ok {
		return FileChooserMessage{}, false
	}
	msg := FileChooserMessage{Type: FileChooserType, Pending: true, BackendNodeID: o.BackendNodeID, Multiple: o.Multiple, Staged: []StagedFileInfo{}}
	for _, f := range o.Staged {
		msg.Staged = append(msg.Staged, StagedFileInfo{Name: f.Name, Size: f.Size})
	}
	return msg, true
}

// AttachStagedFile implements FileAttachSession. Only a fixed reason code
// leaves this function.
func (s fileAttachManagerSession) AttachStagedFile(ctx context.Context, id string, backendNodeID int, stagedName string) string {
	_, err := s.m.HumanAttachStagedFile(ctx, id, backendNodeID, stagedName)
	return platform.AttachFailureReason(err)
}
