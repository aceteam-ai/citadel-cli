// internal/jobs/cobrowse_session.go
//
// Interactive browser-session job handler (issue #793). Bridges the node's job stream
// to the multi-session CobrowseSessionManager so a caller can start, query, and stop
// isolated, concurrently-running browser sessions on the node.
//
// A single COBROWSE_SESSION job type carries an "action" payload field (start /
// status / stop / reset / navigate / screenshot / click / type / extract / handoff /
// resume, issue #978 added the last six), keeping the worker registration to one
// entry -- mirroring the single-session COBROWSE handler's wire shape. Each job is one
// short lifecycle or scripted-interaction action; the browser session itself is a
// long-lived process owned by the manager, not by any one job. The handler returns a
// JSON document as its output bytes so the backend can parse a structured result.
//
// The six #978 actions are all addressed by a required "session_id" field (unlike the
// old singleton COBROWSE job, which has exactly one implicit session) and are refused
// with the session's driver-arbitration error (platform.ErrHandedOff, surfaced
// verbatim) while a human is attached to that session -- see
// platform/cobrowse_session_actions.go for the full arbitration contract.
package jobs

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
	"github.com/aceteam-ai/citadel-cli/internal/cobrowseprofile"
	"github.com/aceteam-ai/citadel-cli/internal/cobrowsestream"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/services"
)

// Session lifecycle action types carried in the job payload's "action" field.
const (
	CobrowseSessionActionStart          = "start"
	CobrowseSessionActionStatus         = "status"
	CobrowseSessionActionResult         = "action_result"
	CobrowseSessionActionStop           = "stop"
	CobrowseSessionActionListDownloads  = "list_downloads"
	CobrowseSessionActionReadDownload   = "read_download"
	CobrowseSessionActionDeleteDownload = "delete_download"
	// CobrowseSessionActionReset discards the encrypted persistent profile named
	// in the "profile" field. It requires NO pin: under the node's no-recovery
	// master-PIN model a forgotten PIN can never unlock the profile again, so
	// reset is the only escape hatch and must work without it.
	CobrowseSessionActionReset = "reset"
	// CobrowseSessionActionLockProfiles seals and stops every session on this
	// node that runs a saved (persistent) profile, through the same custody
	// stop a recovery stop uses. Throwaway sessions keep running. It needs no
	// secret and is safe to repeat (citadel-cli#2596).
	CobrowseSessionActionLockProfiles = "lock_profiles"

	// Session-scoped CDP scripting actions (issue #978). Each requires
	// "session_id"; see startSession's PIN handling note -- none of these read
	// or touch "pin" at all, since they operate on an already-running session.
	CobrowseSessionActionNavigate      = "navigate"
	CobrowseSessionActionScreenshot    = "screenshot"
	CobrowseSessionActionClick         = "click"
	CobrowseSessionActionInspectTarget = "inspect_target"
	CobrowseSessionActionType          = "type"
	CobrowseSessionActionSelect        = "select"
	CobrowseSessionActionKey           = "key"
	CobrowseSessionActionScroll        = "scroll"
	CobrowseSessionActionSetViewport   = "set_viewport"
	// CobrowseSessionActionConsoleRead pages through the session's captured
	// console (platform.ConsoleCaptureV1).
	CobrowseSessionActionConsoleRead = "console_read"
	// CobrowseSessionActionSetDevice applies a device preset (platform.DevicePresetsV1).
	CobrowseSessionActionSetDevice  = "set_device"
	CobrowseSessionActionExtract    = "extract"
	CobrowseSessionActionFormSchema = "form_schema"
	// CobrowseSessionActionSnapshot lists the page's visible controls, headings
	// and text (platform.SnapshotV1).
	CobrowseSessionActionSnapshot = "snapshot"
	// CobrowseSessionActionFindText finds visible elements by their text
	// (platform.FindTextV1).
	CobrowseSessionActionFindText = "find_text"
	// CobrowseSessionActionFill fills up to 50 fields in one job
	// (platform.BatchFillV1); see parseFillAction for the payload.
	CobrowseSessionActionFill = "fill"
	// CobrowseSessionActionNetworkRead pages the session's redacted request log
	// (platform.NetworkCaptureV1).
	CobrowseSessionActionNetworkRead = "network_read"
	// CobrowseSessionActionSetThrottle applies one network preset to the active
	// page (platform.NetworkThrottleV1).
	CobrowseSessionActionSetThrottle = "set_throttle"
	// Driver arbitration actions (issue #978): hand a session's scripting
	// control to the human, or return it to the agent.
	CobrowseSessionActionHandoff = "handoff"
	// File upload (citadel-cli#1721): stage bytes into the session's private
	// staging dir, then fill a file input with one staged file.
	CobrowseSessionActionStageFile    = "stage_file"
	CobrowseSessionActionSetFileInput = "set_file_input"
	CobrowseSessionActionResume       = "resume"
)

// CobrowseStageBytesKey is the stage_file payload field carrying the file's
// bytes (standard base64). It is a retained-copy secret: see jobprivacy.BytesKey.
const CobrowseStageBytesKey = jobprivacy.BytesKey

// CobrowseExtractMaxCharsKey is the extract action's optional output bound. The
// node applies it inside the page, before text or requested attributes cross
// CDP; the value covers both together. Absent means unbounded (legacy) output.
const CobrowseExtractMaxCharsKey = "max_chars"

// CobrowseSessionHandler handles COBROWSE_SESSION jobs by delegating to the node's
// CobrowseSessionManager singleton.
type CobrowseSessionHandler struct {
	manager *platform.CobrowseSessionManager
	// Enabled gates stage_file and set_file_input on the node's Files
	// permission, read live per job (as FILE_WRITE_BYTES does). Unset denies:
	// a handler built without a permission source never writes a user file.
	// Other session actions are not affected.
	Enabled func() bool

	recoveryNodeID string
	recoveryOrgID  string
	recoveryRoot   func() string
	recoveryOps    func(*nexus.Job) recoveryBrowserOps

	// sealed overrides the sealed unlock dependencies (tests).
	sealed *sealedDeps
}

func (h *CobrowseSessionHandler) filesAllowed() bool {
	return h.Enabled != nil && h.Enabled()
}

// NewCobrowseSessionHandler constructs an interactive browser-session handler.
func NewCobrowseSessionHandler() *CobrowseSessionHandler {
	return NewCobrowseSessionHandlerForNode("", "")
}

// NewCobrowseSessionHandlerForNode enables scoped recovery only for a configured
// node identity and the organization that owns this node's per-node stream.
// Legacy paid starts without recovery scope retain their path.
func NewCobrowseSessionHandlerForNode(nodeID, orgID string) *CobrowseSessionHandler {
	return &CobrowseSessionHandler{recoveryNodeID: nodeID, recoveryOrgID: orgID, recoveryRoot: network.GetNodeConfigDir}
}

// NewCobrowseSessionHandlerWithManager uses an isolated session manager. Production
// uses NewCobrowseSessionHandler and the node-wide tracked manager.
func NewCobrowseSessionHandlerWithManager(m *platform.CobrowseSessionManager) *CobrowseSessionHandler {
	return &CobrowseSessionHandler{manager: m}
}

func (h *CobrowseSessionHandler) Execute(ctx JobContext, job *nexus.Job) ([]byte, error) {
	mgr := h.manager
	if mgr == nil {
		mgr = platform.GetCobrowseSessionManager()
	}
	if actionID, present := job.Payload["action_id"]; present && job.Payload["action"] != CobrowseSessionActionResult {
		switch job.Payload["action"] {
		case CobrowseSessionActionClick, CobrowseSessionActionNavigate, CobrowseSessionActionType,
			CobrowseSessionActionSelect, CobrowseSessionActionKey, CobrowseSessionActionScroll,
			CobrowseSessionActionSetFileInput:
		default:
			return nil, fmt.Errorf("action_id is unsupported for this action")
		}
		return mgr.RunActionOnce(job.Payload["session_id"], actionID, job.Payload,
			func() ([]byte, error) { return h.executeWithManager(ctx, job, mgr) })
	}
	return h.executeWithManager(ctx, job, mgr)
}

func (h *CobrowseSessionHandler) executeWithManager(ctx JobContext, job *nexus.Job, mgr *platform.CobrowseSessionManager) ([]byte, error) {
	action, id, target := job.Payload["action"], job.Payload["session_id"], job.Payload["target_id"]
	tracked := id != "" && mgr.SessionTargetsEnabled(id)
	var out []byte
	var err error
	run := func() error { out, err = h.execute(ctx, job, mgr); return err }
	switch action {
	case CobrowseSessionActionNavigate, CobrowseSessionActionClick, CobrowseSessionActionType, CobrowseSessionActionSelect, CobrowseSessionActionKey, CobrowseSessionActionScroll, CobrowseSessionActionFill:
		if id != "" && (tracked || target != "" || job.Payload["approval"] != "" || mgr.SessionEffectGuardRequested(id)) {
			err = mgr.WithEffectActionApproval(id, target, job.Payload["approval"], run)
		} else {
			err = run()
		}
	case CobrowseSessionActionHandoff, CobrowseSessionActionResume:
		if id != "" && (tracked || target != "") {
			err = mgr.WithTargetAssertion(id, target, run)
		} else {
			err = run()
		}
	case CobrowseSessionActionScreenshot, CobrowseSessionActionExtract, CobrowseSessionActionInspectTarget, CobrowseSessionActionFormSchema, CobrowseSessionActionSnapshot, CobrowseSessionActionFindText:
		if (action == CobrowseSessionActionFormSchema || action == CobrowseSessionActionSnapshot || action == CobrowseSessionActionFindText) && target != "" {
			return nil, fmt.Errorf("target_id is not supported for %s", action)
		}
		if id != "" && tracked {
			err = mgr.WithTargetAssertion(id, "", run)
		} else {
			err = run()
		}
	case CobrowseSessionActionSetViewport, CobrowseSessionActionSetDevice:
		err = run()
	case CobrowseSessionActionStatus:
		// Status validates target_id after parsing the thumbnail option.
		err = run()
	case CobrowseSessionActionSetFileInput:
		// The approved chooser path validates target_id under the session
		// action lock. The legacy selector path rejects target_id below.
		err = run()
	default:
		if target != "" {
			return nil, fmt.Errorf("target_id is not supported for %s", action)
		}
		err = run()
	}
	if err != nil {
		return nil, err
	}
	// Decorate every successful session action, including non-status read results.
	// Reset and list/capabilities are not addressed to a browser page.
	if id != "" && (action == CobrowseSessionActionExtract || action == CobrowseSessionActionSelect) {
		st, ok := mgr.SessionStatus(id)
		if !ok && tracked {
			return nil, platform.ErrNotStarted
		}
		if ok {
			return decorateTargetResult(out, st)
		}
	}
	return out, nil
}

// endedStatusResult is the status of a session that ended with a recorded
// reason. A session sealed by lock_profiles also carries profile_locked_at.
func endedStatusResult(id string, e platform.EndedSession) ([]byte, error) {
	out := map[string]any{
		"id": id, "state": "ended", "ended_reason": e.Reason,
		"detail": e.Detail, "ended_at": e.At,
	}
	if e.ProfileLockedAt != "" {
		out["profile_locked_at"] = e.ProfileLockedAt
	}
	return json.Marshal(out)
}

func decorateTargetResult(out []byte, st platform.CobrowseSessionStatus) ([]byte, error) {
	if !slices.Contains(st.Features, "tabs") {
		return out, nil
	}
	var result map[string]any
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, err
	}
	result["active_target"] = st.ActiveTarget
	targets := st.Targets
	if targets == nil {
		targets = []platform.CobrowseTarget{}
	}
	result["targets"], result["open_targets"], result["features"] = targets, len(targets), st.Features
	if st.Interstitial != "" {
		result["interstitial"] = st.Interstitial
	}
	return json.Marshal(result)
}

func (h *CobrowseSessionHandler) execute(ctx JobContext, job *nexus.Job, mgr *platform.CobrowseSessionManager) ([]byte, error) {
	action := job.Payload["action"]
	if action == "" {
		return nil, fmt.Errorf("job payload missing 'action' field")
	}
	// Log the action and profile name only; the "pin" field is a secret and is
	// never logged here or passed anywhere but nodevault's Unlock.
	ctx.Log("info", "     - [Job %s] browser-session action: %s", job.ID, action)

	if action == CobrowseSessionActionStart && hasSealedFields(job) {
		if hasRecoveryScope(job) {
			return nil, fmt.Errorf("a sealed profile start does not support recovery scope yet")
		}
		return h.sealedStart(mgr, job)
	}
	if action == "job_status" || action == "stop_by_job_id" || (action == "start" && hasRecoveryScope(job)) {
		return h.recoverJob(action, job, mgr)
	}

	expectedSite, err := parseExpectedSite(action, job.Payload)
	if err != nil {
		return nil, err
	}

	switch action {
	case "capabilities":
		features := []string{"viewport", platform.CobrowseActionReplayV1, "egress_guard", "cobrowse.form_schema.v1"}
		if mgr.TargetsEnabled() {
			features = append(features, "tabs")
		}
		features = append(features, platform.BatchFillV1, platform.SnapshotV1, platform.FindTextV1, platform.DevicePresetsV1, platform.ConsoleCaptureV1)
		out := map[string]any{}
		out["profile_isolation"] = platform.ProfileIsolation()
		out["features"] = h.sealedCapabilities(ctx, out, features)
		return json.Marshal(out)
	case CobrowseSessionActionUnlockChallenge:
		return h.unlockChallenge(job)
	case CobrowseSessionActionStart:
		if job.Payload["effect_guard"] == "standby_v1" && (!h.recoveryBound() || job.SourceQueue != fmt.Sprintf("jobs:v1:shell:org_%s:node:%s", h.recoveryOrgID, h.recoveryNodeID)) {
			return nil, fmt.Errorf("effect guard standby requires the bound node stream")
		}
		return startSession(mgr, job)
	case "arm_effect_guard":
		if !h.recoveryBound() || job.SourceQueue != fmt.Sprintf("jobs:v1:shell:org_%s:node:%s", h.recoveryOrgID, h.recoveryNodeID) {
			return nil, fmt.Errorf("effect guard arm requires the bound node stream")
		}
		if job.Payload["approval_id"] == "" {
			return nil, fmt.Errorf("effect guard arm requires approval_id")
		}
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("effect guard arm requires session_id")
		}
		sites, err := parseEffectSites(job.Payload["granted_sites"])
		if err != nil {
			return nil, err
		}
		st, err := mgr.ArmEffectGuard(id, job.Payload["approval_id"], sites)
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(st)
	case "effect_decision":
		if !h.recoveryBound() || job.SourceQueue != fmt.Sprintf("jobs:v1:shell:org_%s:node:%s", h.recoveryOrgID, h.recoveryNodeID) {
			return nil, fmt.Errorf("effect decision requires the bound node stream")
		}
		id, effectID := job.Payload["session_id"], job.Payload["effect_id"]
		if id == "" || effectID == "" {
			return nil, fmt.Errorf("effect decision requires session_id and effect_id")
		}
		decision := job.Payload["decision"]
		if decision != "allow" && decision != "deny" {
			return nil, fmt.Errorf("effect decision must be allow or deny")
		}
		if err := mgr.ServerDecideEffect(id, effectID, decision == "allow"); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]string{"session_id": id, "effect_id": effectID, "decision": decision})
	case CobrowseSessionActionResult:
		id, actionID := job.Payload["session_id"], job.Payload["action_id"]
		if id == "" || actionID == "" {
			return nil, fmt.Errorf("action_result requires session_id and action_id")
		}
		result, actionErr, found, pending, err := mgr.ActionResult(id, actionID)
		if err != nil {
			return nil, err
		}
		if !found {
			return json.Marshal(map[string]any{"found": false, "reason": "missing_or_evicted"})
		}
		if pending {
			return json.Marshal(map[string]any{"found": true, "pending": true})
		}
		if actionErr != nil {
			return json.Marshal(map[string]any{"found": true, "error": actionErr.Error()})
		}
		return json.Marshal(map[string]any{"found": true, "result": json.RawMessage(result)})

	case CobrowseSessionActionStatus:
		// With a session_id, report that one session. Without, list every session --
		// the queryable-state contract, always answerable even with none running.
		id := job.Payload["session_id"]
		thumbnail := false
		if raw := job.Payload["thumbnail"]; raw != "" {
			var err error
			thumbnail, err = strconv.ParseBool(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid thumbnail option")
			}
		}
		if job.Payload["target_id"] != "" && !thumbnail {
			return nil, fmt.Errorf("target_id is not supported for status without thumbnail")
		}
		if id == "" {
			if thumbnail {
				return nil, fmt.Errorf("thumbnail requires a 'session_id' field")
			}
			return sessionListResult(mgr.List())
		}
		st, ok := mgr.SessionStatus(id)
		if !ok {
			if e, ended := mgr.EndedSession(id); ended {
				return endedStatusResult(id, e)
			}
			return nil, fmt.Errorf("no such browser session: %q", id)
		}
		if !thumbnail {
			return sessionStatusResult(mgr.WithPageSignals(st))
		}
		// Both passive reads share the normal status window. Thumbnail failure
		// leaves status usable, with no image returned.
		type thumbResult struct {
			image string
			page  platform.CobrowseTarget
			err   error
		}
		result := make(chan thumbResult, 1)
		go func() {
			image, page, err := mgr.ThumbnailTarget(id, job.Payload["target_id"])
			result <- thumbResult{image, page, err}
		}()
		deadline := time.After(2 * time.Second)
		st = mgr.WithPageSignals(st)
		out, err := sessionStatusResult(st)
		if err != nil {
			return nil, err
		}
		select {
		case thumb := <-result:
			if thumb.err == nil {
				var fields map[string]any
				if err := json.Unmarshal(out, &fields); err != nil {
					return nil, err
				}
				image := map[string]any{"image": thumb.image, "format": "jpeg"}
				if thumb.page.ID != "" {
					image["target_id"] = thumb.page.ID
				}
				fields["thumbnail"] = image
				return json.Marshal(fields)
			}
		case <-deadline:
		}
		return out, nil

	case CobrowseSessionActionFormSchema:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("form_schema requires a 'session_id' field")
		}
		schema, err := mgr.FormSchema(id)
		if err != nil {
			return nil, err
		}
		return json.Marshal(schema)

	case CobrowseSessionActionConsoleRead:
		id, since, limit, err := parseConsoleRead(job.Payload)
		if err != nil {
			return nil, err
		}
		page, err := mgr.ConsoleRead(id, since, limit)
		if err != nil {
			return nil, err
		}
		return json.Marshal(page)

	case CobrowseSessionActionSnapshot:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("snapshot requires a 'session_id' field")
		}
		if job.Payload["frame"] != "" {
			return nil, fmt.Errorf("frame is not supported for snapshot")
		}
		snapshot, err := mgr.Snapshot(id)
		if err != nil {
			return nil, err
		}
		return json.Marshal(snapshot)

	case CobrowseSessionActionFindText:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("find_text requires a 'session_id' field")
		}
		if job.Payload["frame"] != "" {
			return nil, fmt.Errorf("frame is not supported for find_text")
		}
		exact := job.Payload["exact"]
		if exact != "" && exact != "true" && exact != "false" {
			return nil, fmt.Errorf("find_text 'exact' must be true or false")
		}
		found, err := mgr.FindText(id, job.Payload["text"], exact == "true")
		if err != nil {
			return nil, err
		}
		return json.Marshal(found)

	case CobrowseSessionActionSetThrottle:
		id, preset := job.Payload["session_id"], job.Payload["preset"]
		if id == "" || preset == "" {
			return nil, fmt.Errorf("set_throttle requires session_id and preset")
		}
		st, err := mgr.SetThrottle(id, preset)
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionNetworkRead:
		id, since, limit, err := parseNetworkRead(job.Payload)
		if err != nil {
			return nil, err
		}
		page, err := mgr.NetworkRead(id, since, limit)
		if err != nil {
			return nil, err
		}
		return json.Marshal(page)

	case CobrowseSessionActionListDownloads:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("list_downloads requires a 'session_id' field")
		}
		files, err := mgr.ListSessionDownloads(id)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"downloads": files})

	case CobrowseSessionActionReadDownload:
		id, downloadID := job.Payload["session_id"], job.Payload["download_id"]
		if id == "" || downloadID == "" {
			return nil, fmt.Errorf("read_download requires session_id and download_id")
		}
		file, data, err := mgr.ReadSessionDownload(id, downloadID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"id": file.ID, "name": file.Name, "size": file.Size, "bytes_base64": base64.StdEncoding.EncodeToString(data)})

	case CobrowseSessionActionDeleteDownload:
		id, downloadID := job.Payload["session_id"], job.Payload["download_id"]
		if id == "" || downloadID == "" {
			return nil, fmt.Errorf("delete_download requires session_id and download_id")
		}
		if err := mgr.DeleteSessionDownload(id, downloadID); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"deleted": downloadID})

	case CobrowseSessionActionStop:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("stop requires a 'session_id' field")
		}
		st, _ := mgr.SessionStatus(id)
		if err := mgr.Stop(id); err != nil {
			return nil, err
		}
		out, _ := json.Marshal(map[string]any{"stopped": id})
		st.ActiveTarget = ""
		st.Targets = nil
		st.OpenTargets = 0
		return decorateTargetResult(out, st)

	case CobrowseSessionActionLockProfiles:
		res := mgr.LockProfiles()
		return json.Marshal(map[string]any{"stopped": res.Locked, "failed": res.Failed})

	case CobrowseSessionActionReset:
		name := job.Payload["profile"]
		if name == "" {
			return nil, fmt.Errorf("reset requires a 'profile' field")
		}
		if err := RestrictGenericCobrowse(name); err != nil {
			return nil, err
		}
		if err := cobrowseprofile.Reset(network.GetNodeConfigDir(), name); err != nil {
			return nil, err
		}
		out, _ := json.Marshal(map[string]any{"reset": name})
		return out, nil

	case CobrowseSessionActionNavigate:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("navigate requires a 'session_id' field")
		}
		url := job.Payload["url"]
		if url == "" {
			return nil, fmt.Errorf("navigate requires a 'url' field")
		}
		st, err := mgr.Navigate(id, url)
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionSetViewport:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("set_viewport requires a 'session_id' field")
		}
		width, height, _, err := parseCobrowseViewport(job.Payload, true)
		if err != nil {
			return nil, err
		}
		st, err := mgr.SetViewportForTarget(id, job.Payload["target_id"], width, height)
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionSetDevice:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("set_device requires a 'session_id' field")
		}
		st, err := mgr.SetDevice(id, job.Payload["target_id"], job.Payload["device"])
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionScreenshot:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("screenshot requires a 'session_id' field")
		}
		fullPage := false
		switch job.Payload["full_page"] {
		case "", "false":
		case "true":
			fullPage = true
		default:
			return nil, fmt.Errorf("screenshot 'full_page' must be true or false")
		}
		var img string
		var st platform.CobrowseSessionStatus
		var page platform.CobrowseTarget
		var err error
		if !fullPage && !mgr.SessionTargetsEnabled(id) && job.Payload["target_id"] == "" {
			// Preserve main's single-connection screenshot and status read for
			// legacy sessions; tracked reads also carry the selected page.
			img, st, err = mgr.ScreenshotStatus(id)
		} else {
			if fullPage {
				img, page, err = mgr.ScreenshotFullPage(id, job.Payload["target_id"])
			} else {
				img, page, err = mgr.ScreenshotTarget(id, job.Payload["target_id"])
			}
			if err == nil {
				var ok bool
				st, ok = mgr.SessionStatus(id)
				if !ok {
					return nil, platform.ErrNotStarted
				}
			}
		}
		if err != nil {
			return nil, err
		}
		return sessionScreenshotResult(img, st, page)

	case CobrowseSessionActionClick:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("click requires a 'session_id' field")
		}
		selector := job.Payload["selector"]
		x, y, hasCoords, err := parseClickCoords(job.Payload)
		if err != nil {
			return nil, err
		}
		if selector == "" && !hasCoords {
			return nil, fmt.Errorf("click requires a 'selector' field or both 'x' and 'y' fields")
		}
		var st platform.CobrowseSessionStatus
		if frame := job.Payload["frame"]; frame != "" {
			if hasCoords {
				return nil, fmt.Errorf("frame click requires a selector without coordinates")
			}
			if expected, guarded := job.Payload["expected_target_token"]; guarded {
				st, err = mgr.ClickFrameGuarded(id, frame, selector, expected)
			} else {
				st, err = mgr.ClickFrame(id, frame, selector)
			}
		} else if expected, guarded := job.Payload["expected_target_token"]; guarded {
			st, err = mgr.ClickGuarded(id, selector, x, y, expected)
		} else {
			st, err = mgr.Click(id, selector, x, y)
		}
		if err != nil {
			return actionFailureResult(err, job.Payload["report_partial"] == "true")
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionInspectTarget:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("inspect_target requires a 'session_id' field")
		}
		kind := job.Payload["kind"]
		if kind == "" {
			kind = "click"
		}
		if kind != "click" && kind != "key" && kind != "type" && kind != "select" {
			return nil, fmt.Errorf("inspect_target has an unsupported kind")
		}
		selector := job.Payload["selector"]
		x, y, hasCoords, err := parseClickCoords(job.Payload)
		if err != nil {
			return nil, err
		}
		if kind == "click" && (selector == "") == !hasCoords {
			return nil, fmt.Errorf("inspect_target requires exactly one selector or coordinate pair")
		}
		frame := job.Payload["frame"]
		if frame != "" && hasCoords {
			return nil, fmt.Errorf("inspect_target with a frame requires a selector without coordinates")
		}
		info, err := mgr.InspectTarget(id, platform.TargetProbe{Kind: kind, Selector: selector, X: x, Y: y, Frame: frame})
		if err != nil {
			return nil, err
		}
		return targetProbeResult(info, kind)

	case CobrowseSessionActionType:
		id, text, opts, err := parseTypeAction(job.Payload)
		if err != nil {
			return nil, err
		}
		opts.Frame = job.Payload["frame"]
		opts.ExpectedSite = expectedSite
		st, err := mgr.TypeWith(id, text, opts)
		if err != nil {
			return actionFailureResult(err, job.Payload["report_partial"] == "true")
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionFill:
		id, fields, opts, err := parseFillAction(job.Payload)
		if err != nil {
			return nil, err
		}
		opts.Budget = fillBudget(ctx, job.Payload)
		res, err := mgr.Fill(id, fields, opts)
		if err != nil {
			return nil, err
		}
		return fillResult(res)

	case CobrowseSessionActionSelect:
		id, selector := job.Payload["session_id"], job.Payload["selector"]
		value, label := job.Payload["value"], job.Payload["label"]
		if id == "" || selector == "" || (value == "" && label == "") || (value != "" && label != "") {
			return nil, fmt.Errorf("select requires session_id, selector, and exactly one of value or label")
		}
		selected, err := mgr.SelectOnSite(id, job.Payload["frame"], selector, value, label, expectedSite)
		if err != nil {
			return nil, err
		}
		return json.Marshal(selected)

	case CobrowseSessionActionKey:
		id, key, modifiers, err := parseKeyAction(job.Payload)
		if err != nil {
			return nil, err
		}
		st, err := mgr.KeyOnSite(id, key, modifiers, expectedSite)
		if err != nil {
			return actionFailureResult(err, job.Payload["report_partial"] == "true")
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionScroll:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("scroll requires session_id")
		}
		dx, err := strconv.ParseFloat(job.Payload["dx"], 64)
		if err != nil {
			return nil, fmt.Errorf("scroll requires numeric dx: %w", err)
		}
		dy, err := strconv.ParseFloat(job.Payload["dy"], 64)
		if err != nil {
			return nil, fmt.Errorf("scroll requires numeric dy: %w", err)
		}
		x, y, hasCoords, err := parseClickCoords(job.Payload)
		if err != nil {
			return nil, err
		}
		if job.Payload["selector"] == "" && !hasCoords {
			return nil, fmt.Errorf("scroll requires selector or both x and y")
		}
		st, err := mgr.ScrollOnSite(id, job.Payload["selector"], x, y, dx, dy, expectedSite)
		if err != nil {
			return actionFailureResult(err, job.Payload["report_partial"] == "true")
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionExtract:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("extract requires a 'session_id' field")
		}
		selector := job.Payload["selector"]
		if selector == "" {
			return nil, fmt.Errorf("extract requires a 'selector' field")
		}
		maxChars, err := parseExtractMaxChars(job.Payload)
		if err != nil {
			return nil, err
		}
		result, page, err := mgr.ExtractTargetFrameBounded(id, job.Payload["target_id"], job.Payload["frame"], selector, parseAttrNames(job.Payload["attrs"]), maxChars)
		if err != nil {
			return nil, err
		}
		out, err := json.Marshal(result)
		if err == nil && page.ID != "" {
			var fields map[string]any
			if err = json.Unmarshal(out, &fields); err == nil {
				fields["target_id"] = page.ID
				out, err = json.Marshal(fields)
			}
		}
		if err != nil {
			return nil, err
		}
		return out, nil

	case CobrowseSessionActionStageFile:
		if !h.filesAllowed() {
			return nil, ErrFilesDisabled
		}
		id, name := job.Payload["session_id"], job.Payload["name"]
		if id == "" || name == "" {
			return nil, fmt.Errorf("stage_file requires session_id and name")
		}
		if err := platform.ValidateStagedName(name); err != nil {
			return nil, err
		}
		// Size is checked on the encoded form first so an oversized payload is
		// refused before it is decoded into a second copy.
		encoded := job.Payload[CobrowseStageBytesKey]
		if base64.StdEncoding.DecodedLen(len(encoded)) > platform.MaxCobrowseStagedFileBytes+2 {
			return nil, platform.ErrStagedTooLarge
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("stage_file %s is not valid base64", CobrowseStageBytesKey)
		}
		staged, err := mgr.StageFile(id, name, data)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{
			"session_id": id, "name": staged.Name, "size": staged.Size, "sha256": staged.SHA256,
		})

	case CobrowseSessionActionSetFileInput:
		if !h.filesAllowed() {
			return nil, ErrFilesDisabled
		}
		id, selector, staged := job.Payload["session_id"], job.Payload["selector"], job.Payload["staged_name"]
		if id == "" || staged == "" {
			return nil, fmt.Errorf("set_file_input requires session_id and staged_name")
		}
		expected := job.Payload["expected_url"]
		if expected == "" {
			return nil, fmt.Errorf("set_file_input requires 'expected_url'")
		}
		var nodeID int
		if raw := job.Payload["backend_node_id"]; raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("set_file_input 'backend_node_id' is not a positive integer")
			}
			nodeID = n
		}
		if (selector == "") == (nodeID == 0) {
			return nil, fmt.Errorf("set_file_input requires exactly one of 'selector' or 'backend_node_id'")
		}
		var st platform.CobrowseSessionStatus
		var err error
		if nodeID != 0 {
			generation, parseErr := strconv.ParseUint(job.Payload["chooser_id"], 10, 64)
			if parseErr != nil || generation == 0 {
				return nil, fmt.Errorf("set_file_input requires a positive chooser_id")
			}
			st, err = mgr.SetFileInputApproved(id, staged, platform.ApprovedChooserFill{
				BackendNodeID: nodeID, ChooserID: generation,
				TargetID: job.Payload["target_id"], ExpectedURL: expected,
				StagedSHA256: job.Payload["staged_sha256"], FilesAllowed: h.filesAllowed,
			})
		} else {
			if job.Payload["target_id"] != "" {
				return nil, fmt.Errorf("target_id is not supported for selector set_file_input")
			}
			st, err = mgr.SetFileInput(id, selector, nodeID, staged, expected)
		}
		if err != nil {
			return actionFailureResult(err, job.Payload["report_partial"] == "true")
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionHandoff:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("handoff requires a 'session_id' field")
		}
		st, err := mgr.Handoff(id)
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(st)

	case CobrowseSessionActionResume:
		id := job.Payload["session_id"]
		if id == "" {
			return nil, fmt.Errorf("resume requires a 'session_id' field")
		}
		st, err := mgr.Resume(id)
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(st)

	default:
		return nil, fmt.Errorf("unknown browser-session action: %q", action)
	}
}

func targetProbeResult(info platform.TargetInfo, kind string) ([]byte, error) {
	out, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	if !info.Resolved {
		return out, nil
	}
	if info.GuardToken == "" {
		return nil, platform.ErrTargetChanged
	}
	var result map[string]any
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, err
	}
	if kind == "click" {
		if localcobrowse.GuardedTopLevelGET(info) {
			result["top_level_get"] = true
			result["in_form"] = false
		}
	}
	return json.Marshal(result)
}

// parseClickCoords reads the optional "x"/"y" payload fields as an explicit
// viewport coordinate. Both must be present and numeric for hasCoords to be
// true; a payload with neither field simply reports hasCoords=false (the
// caller falls back to the selector form), while a payload with one field set
// and not the other, or a non-numeric value, is a clear input error rather
// than a silently-ignored partial coordinate.
func parseClickCoords(payload map[string]string) (x, y *float64, hasCoords bool, err error) {
	xStr, hasX := payload["x"]
	yStr, hasY := payload["y"]
	if !hasX && !hasY {
		return nil, nil, false, nil
	}
	if !hasX || !hasY {
		return nil, nil, false, fmt.Errorf("click requires both 'x' and 'y' when either is given")
	}
	xf, xerr := strconv.ParseFloat(xStr, 64)
	if xerr != nil {
		return nil, nil, false, fmt.Errorf("click 'x' is not a number: %w", xerr)
	}
	yf, yerr := strconv.ParseFloat(yStr, 64)
	if yerr != nil {
		return nil, nil, false, fmt.Errorf("click 'y' is not a number: %w", yerr)
	}
	return &xf, &yf, true, nil
}

// parseExtractMaxChars reads the extract action's optional max_chars bound. An
// absent or empty field means no bound, preserving legacy output for callers
// that do not send one. A negative or non-numeric value is an input error.
func parseExtractMaxChars(payload map[string]string) (int, error) {
	raw := strings.TrimSpace(payload[CobrowseExtractMaxCharsKey])
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("extract 'max_chars' must be a non-negative integer")
	}
	return n, nil
}

// parseNetworkRead validates a network_read payload: session_id, and the
// optional since_seq and limit.
func parseNetworkRead(payload map[string]string) (string, uint64, int, error) {
	id, since, limit := payload["session_id"], uint64(0), platform.DefaultNetworkReadLimit
	if id == "" {
		return "", 0, 0, fmt.Errorf("network_read requires a 'session_id' field")
	}
	var err error
	if raw := payload["since_seq"]; raw != "" {
		if since, err = strconv.ParseUint(raw, 10, 64); err != nil {
			return "", 0, 0, fmt.Errorf("network_read 'since_seq' must be a non-negative integer")
		}
	}
	if raw := payload["limit"]; raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit < 1 {
			return "", 0, 0, fmt.Errorf("network_read 'limit' must be a positive integer")
		}
	}
	return id, since, limit, nil
}

// parseAttrNames splits the extract action's optional "attrs" field (a
// comma-separated attribute name list, e.g. "href,id") into a slice, trimming
// whitespace and dropping empty entries. An empty/absent field yields no
// requested attributes (extract still returns "text").
func parseAttrNames(raw string) []string {
	if raw == "" {
		return nil
	}
	var attrs []string
	for _, a := range strings.Split(raw, ",") {
		a = strings.TrimSpace(a)
		if a != "" {
			attrs = append(attrs, a)
		}
	}
	return attrs
}

// startSession launches one browser session. When the payload carries a "profile"
// name it launches with the encrypted, PIN-unlocked persistent profile of that
// name; the "pin" field is REQUIRED in that case and unlocks the shared node vault
// at use time. Absent/wrong PIN fails closed (no session, no plaintext profile) —
// a present "profile" NEVER silently falls back to a throwaway session, since that
// would look like "logged out" and break the persistence contract. With no
// "profile" field it launches a throwaway session exactly as before.
func startSession(mgr *platform.CobrowseSessionManager, job *nexus.Job) ([]byte, error) {
	if policy := job.Payload["download"]; policy != "" && policy != "allow" && policy != "deny" {
		return nil, fmt.Errorf("unsupported download policy")
	}
	width, height, hasViewport, err := parseCobrowseViewport(job.Payload, false)
	if err != nil {
		return nil, err
	}
	var effectSites map[string]struct{}
	effectStandby := false
	switch job.Payload["effect_guard"] {
	case "":
		if job.Payload["granted_sites"] != "" {
			return nil, fmt.Errorf("granted_sites requires effect_guard")
		}
	case "held_effects_v1":
		effectSites, err = parseEffectSites(job.Payload["granted_sites"])
		if err != nil {
			return nil, err
		}
	case "standby_v1":
		if job.Payload["granted_sites"] != "" {
			return nil, fmt.Errorf("standby cannot carry granted_sites")
		}
		effectStandby = true
	default:
		return nil, fmt.Errorf("unsupported effect_guard mode")
	}
	start := func(profile platform.SessionProfile) (platform.CobrowseSessionStatus, error) {
		if effectStandby {
			w, h := 0, 0
			if hasViewport {
				w, h = width, height
			}
			return mgr.StartSessionWithEffectStandby(job.Payload["url"], profile, job.Payload["download"] == "deny", w, h)
		}
		if job.Payload["download"] == "deny" {
			w, h := 0, 0
			if hasViewport {
				w, h = width, height
			}
			return mgr.StartSessionWithDownloadDeny(job.Payload["url"], profile, effectSites, w, h)
		}
		if effectSites == nil {
			if hasViewport {
				return mgr.StartSessionWithViewport(job.Payload["url"], profile, width, height)
			}
			return mgr.StartSessionWithProfile(job.Payload["url"], profile)
		}
		st, err := mgr.StartSessionWithEffectGuard(job.Payload["url"], profile, effectSites)
		if err != nil || !hasViewport {
			return st, err
		}
		st, err = mgr.SetViewport(st.ID, width, height)
		if err != nil {
			_ = mgr.Stop(st.ID)
		}
		return st, err
	}
	name := job.Payload["profile"]
	if name == "" {
		st, err := start(nil)
		if err != nil {
			return nil, err
		}
		return sessionStatusResult(mgr.WithPageSignals(st))
	}
	if effectSites != nil {
		return nil, fmt.Errorf("effect guard v1 requires a fresh browser profile")
	}

	if err := RestrictGenericCobrowse(name); err != nil {
		return nil, err
	}
	pin := job.Payload["pin"]
	if pin == "" {
		return nil, fmt.Errorf("a 'pin' is required to open persistent profile %q", name)
	}
	baseDir := network.GetNodeConfigDir()
	handle, err := cobrowseprofile.OpenHandle(baseDir, name, pin, nodevault.Open(baseDir))
	if err != nil {
		// Wrong/absent PIN, lockout, unconfigured vault, busy profile, or bad name:
		// all fail closed, no session and no plaintext profile materialized.
		if errors.Is(err, nodevault.ErrWeakSecret) {
			// #820: a short access PIN never encrypts data at rest. On this node
			// the master PIN is the profile's only key, so it must be a passphrase.
			return nil, fmt.Errorf("persistent profile %q needs a passphrase, not a short PIN, because it is encrypted on disk: "+
				"rotate the node master PIN to a passphrase of four or more random words with 'citadel passcode rotate' at the node "+
				"(this also changes the secret for remote access to the node): %w", name, err)
		}
		return nil, err
	}
	// Ownership of handle transfers to the manager, which guarantees Close on every
	// path (including a failed start), so there is no Close to do here.
	st, err := start(handle)
	if err != nil {
		return nil, err
	}
	return sessionStatusResult(mgr.WithPageSignals(st))
}

func parseEffectSites(raw string) (map[string]struct{}, error) {
	var sites []string
	if err := json.Unmarshal([]byte(raw), &sites); err != nil || len(sites) == 0 || len(sites) > 16 {
		return nil, fmt.Errorf("effect guard requires 1 to 16 granted sites")
	}
	out := make(map[string]struct{}, len(sites))
	for _, site := range sites {
		u, err := url.Parse(site)
		if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || u.RawPath != "" || u.Port() != "" {
			return nil, fmt.Errorf("granted site must be a schemeful registrable domain")
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("granted site must use http or https")
		}
		domain := browserurl.RegistrableDomain(site)
		if domain == browserurl.UnknownDomain || site != u.Scheme+"://"+domain {
			return nil, fmt.Errorf("granted site must be a schemeful registrable domain")
		}
		out[site] = struct{}{}
	}
	return out, nil
}

// sessionStreamInfo is the additive stream-endpoint hint carried on start/status
// results so the live viewer (#8132) does not have to hardcode the port/path
// convention. A viewer reaches the session over the mesh at
// ws://<node_vpn_ip>:<port><path>?id=<session_id>.
type sessionStreamInfo struct {
	Port int    `json:"port"`
	Path string `json:"path"`
}

// sessionResult is one session's status plus the stream endpoint. The embedded
// status promotes its fields to the top level, so existing fields are unchanged
// and "stream" is purely additive.
type sessionResult struct {
	platform.CobrowseSessionStatus
	Stream sessionStreamInfo `json:"stream"`
}

// sessionScreenshotResult keeps the legacy screenshot fields plus the typed
// browser-interstitial signal, including on untracked sessions.
func sessionScreenshotResult(img string, st platform.CobrowseSessionStatus, page platform.CobrowseTarget) ([]byte, error) {
	pageURL := st.URL
	if page.ID != "" {
		pageURL = page.URL
	}
	fields := map[string]any{"image": img, "format": "png", "driver": string(st.Driver), "url": pageURL}
	if page.ID != "" {
		fields["target_id"] = page.ID
	}
	if st.Interstitial != "" {
		fields["interstitial"] = st.Interstitial
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return decorateTargetResult(out, st)
}

// sessionStatusResult marshals one session's status (plus stream endpoint) to
// JSON output bytes.
func sessionStatusResult(st platform.CobrowseSessionStatus) ([]byte, error) {
	out, err := json.Marshal(sessionResult{
		CobrowseSessionStatus: st,
		Stream: sessionStreamInfo{
			Port: services.CobrowseStreamPort,
			Path: cobrowsestream.StreamPath,
		},
	})
	if err != nil {
		return nil, err
	}
	return decorateTargetResult(out, st)
}

// CobrowseReportPartialKey is the payload flag with which a caller says it
// understands a structured partial-effect result. Without it an incomplete
// action is an error whose message says what happened, because platform tools
// treat any non-error result as success and would audit "clicked".
const CobrowseReportPartialKey = "report_partial"

// actionFailureResult handles an action that hit its deadline or failed after
// it may have acted. Without reportPartial it stays an error (the
// ActionIncompleteError summary: what was scrolled, focused, typed, and that it
// was not retried). With it, the result is a structured done=false status
// carrying the effects, additive to every existing field. A failure that
// changed nothing, and every refusal, is returned unchanged.
func actionFailureResult(err error, reportPartial bool) ([]byte, error) {
	ae, ok := platform.AsActionIncomplete(err)
	if !ok || !ae.Reportable() || !reportPartial {
		return nil, err
	}
	status := ae.Status
	if (ae.Action == CobrowseSessionActionType || ae.Action == CobrowseSessionActionKey) && status.Effects != nil {
		effects := *status.Effects
		if effects.Focused {
			effects.FocusTag = "field"
		}
		status.Effects = &effects
	}
	out, merr := sessionStatusResult(status)
	if merr != nil {
		return nil, err
	}
	var m map[string]any
	if json.Unmarshal(out, &m) != nil {
		return nil, err
	}
	m["done"] = false
	m["timed_out"] = ae.TimedOut
	if ae.Action == CobrowseSessionActionType || ae.Action == CobrowseSessionActionKey {
		// A page or transport Cause can echo the input. Keep effects only in
		// the structured success result, just as the error path does.
		m["error"] = jobprivacy.SafeCobrowseInputError(ae)
	} else {
		m["error"] = ae.Error()
	}
	return json.Marshal(m)
}

// sessionListResult marshals a list of session statuses to JSON output bytes, always
// as a JSON array (never null) so a caller can iterate an empty result unconditionally.
func sessionListResult(list []platform.CobrowseSessionStatus) ([]byte, error) {
	sessions := make([]json.RawMessage, 0, len(list))
	for _, st := range list {
		raw, err := json.Marshal(st)
		if err != nil {
			return nil, err
		}
		out, err := decorateTargetResult(raw, st)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, out)
	}
	// host states what a session needs on this OS, so an empty list on a
	// machine missing a browser still says what to install (citadel-cli#1548).
	return json.Marshal(map[string]any{"sessions": sessions, "host": platform.CobrowseHostInfo()})
}

// parseConsoleRead validates a console_read payload: session_id and the optional
// since_seq and limit. The node returns platform.MaxConsoleEntries at most.
func parseConsoleRead(payload map[string]string) (id string, since uint64, limit int, err error) {
	if id = payload["session_id"]; id == "" {
		return "", 0, 0, fmt.Errorf("console_read requires a 'session_id' field")
	}
	if raw := payload["since_seq"]; raw != "" {
		if since, err = strconv.ParseUint(raw, 10, 64); err != nil {
			return "", 0, 0, fmt.Errorf("console_read 'since_seq' must be a non-negative integer")
		}
	}
	if raw := payload["limit"]; raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit <= 0 {
			return "", 0, 0, fmt.Errorf("console_read 'limit' must be a positive integer")
		}
	}
	return id, since, limit, nil
}

// parseTypeAction validates a type payload: session_id, text, and the optional
// selector and clear (citadel-cli#1730). Empty text is allowed only with clear.
// Refusals name the field, never its value.
func parseTypeAction(payload map[string]string) (string, string, platform.TypeOptions, error) {
	var opts platform.TypeOptions
	id := payload["session_id"]
	if id == "" {
		return "", "", opts, fmt.Errorf("type requires a 'session_id' field")
	}
	switch payload["clear"] {
	case "", "false":
	case "true":
		opts.Clear = true
	default:
		return "", "", opts, fmt.Errorf("type 'clear' must be true or false")
	}
	opts.Selector = payload["selector"]
	if len(opts.Selector) > platform.MaxCobrowseSelectorLen {
		return "", "", opts, platform.ErrSelectorTooLong
	}
	text := payload["text"]
	if text == "" && !opts.Clear {
		return "", "", opts, fmt.Errorf("type requires a 'text' field (empty text is allowed only with clear)")
	}
	return id, text, opts, nil
}

// parseExpectedSite reads the optional expected_site of type, select, key and
// scroll. A present value must be a site key. The other actions that put input
// or files into the page have their own fence or none, so they refuse the field
// instead of running unfenced for a caller that asked for one. An action that
// sends the page no input (status, set_viewport) ignores it.
func parseExpectedSite(action string, payload map[string]string) (string, error) {
	site, present := payload["expected_site"]
	if !present {
		return "", nil
	}
	switch action {
	case CobrowseSessionActionType, CobrowseSessionActionSelect, CobrowseSessionActionKey, CobrowseSessionActionScroll:
	case CobrowseSessionActionClick, CobrowseSessionActionFill, CobrowseSessionActionNavigate, CobrowseSessionActionSetFileInput:
		return "", fmt.Errorf("expected_site is not supported for %s", action)
	default:
		return "", nil
	}
	if !browserurl.ValidExpectedSite(site) {
		return "", platform.ErrExpectedSiteInvalid
	}
	return site, nil
}

// parseKeyAction validates a key payload: session_id, key, and the optional
// modifiers bitmask, a base-10 integer 0 to 15, limited to the
// platform.CheckKeyChord allowlist (anything else is refused).
func parseKeyAction(payload map[string]string) (string, string, int, error) {
	id, key := payload["session_id"], payload["key"]
	if id == "" || key == "" {
		return "", "", 0, fmt.Errorf("key requires session_id and key")
	}
	mods := 0
	if raw, ok := payload["modifiers"]; ok && raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 15 || strconv.Itoa(n) != raw {
			return "", "", 0, platform.ErrModifiersOutRange
		}
		mods = n
	}
	if err := platform.CheckKeyChord(key, mods); err != nil {
		return "", "", 0, err
	}
	return id, key, mods, nil
}
