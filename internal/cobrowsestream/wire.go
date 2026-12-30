// Package cobrowsestream streams a single interactive browser session (#793) to
// a remote viewer and forwards the viewer's input back to it, carried over the
// node's EXISTING mesh transport (a tsnet VPN listener + WebSocket, the same
// mechanism VNC, the terminal server, and the H.264 deskstream #338 use). No new
// relay or socket infrastructure is stood up: the tsnet mesh (with its DERP
// relay for NAT traversal) is the transport, and the mesh is the trust boundary.
//
// Frames come from CDP Page.startScreencast attached to the session's debug
// port; input is applied via CDP Input.dispatchMouseEvent / dispatchKeyEvent.
// This is the node-side complement of the web viewer (#8132), which speaks the
// wire contract defined here.
package cobrowsestream

import (
	"encoding/json"

	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
)

// StreamPath is the WebSocket route the server serves. The session id is passed
// as the "id" query parameter (e.g. ws://<mesh-ip>:5911/cobrowse/stream?id=cb-…).
const StreamPath = "/cobrowse/stream"

// StageFilePath accepts a bounded binary file into one running session's
// private staging directory. Only the coordinator mTLS control listener
// serves this mutating route.
const StageFilePath = "/cobrowse/stage-file"

// HealthPath is a cheap liveness route mirroring the deskstream server.
const HealthPath = "/health"

// --- Server -> viewer -----------------------------------------------------

// InitMessage is the FIRST WebSocket frame the server sends, a TEXT frame with
// this JSON. A viewer MUST read it before decoding any BINARY frame. The wire
// contract is FIXED; do not reorder or rename fields.
//
// Frames that follow are BINARY WebSocket frames, each the raw bytes of one JPEG
// image (the CDP screencast frame, base64-decoded on the node). A viewer renders
// each binary frame directly (e.g. a blob URL), no envelope to parse.
type InitMessage struct {
	Type      string `json:"type"`      // always "init"
	Codec     string `json:"codec"`     // always "mjpeg" (a sequence of standalone JPEGs)
	SessionID string `json:"sessionId"` // the co-browse session being streamed
}

// NewInitMessage builds the init message for a session.
func NewInitMessage(sessionID string) InitMessage {
	return InitMessage{Type: "init", Codec: "mjpeg", SessionID: sessionID}
}

// Marshal returns the JSON bytes for the init TEXT frame.
func (m InitMessage) Marshal() ([]byte, error) { return json.Marshal(m) }

// --- Viewer -> server -----------------------------------------------------

// Input message "type" values a viewer sends as TEXT JSON frames.
const (
	InputTypeMouse         = "mouse"
	InputTypeKey           = "key"
	InputTypePaste         = "paste"
	maxPasteTextBytes      = 4 * 1024
	InputTypeSelectProbe   = "select_probe"
	InputTypeSelect        = "select"
	InputTypeSelectionRead = "selection_read"
	SelectionResultType    = "selection_result"
	maxSelectionBytes      = 4 * 1024
	// InputTypeTargetSwitch and InputTypeTargetClose choose or close one of the
	// session's open pages (tabs and popups). Both need the same live control
	// as any other input.
	InputTypeTargetSwitch = "target_switch"
	InputTypeTargetClose  = "target_close"
	// InputTypeFileAttach answers the page's pending file chooser with a file
	// already staged in this session (citadel-cli#1723). It needs live control
	// like every other input, and is handled only when the session offers it
	// (FileAttachSession); anything else ignores it.
	InputTypeFileAttach = "file_attach"
	// InputTypeEffectDecision allows or denies one request a held-effects
	// session paused. It is the only route that releases a held effect: no
	// job or tool reaches it. It needs an attached viewer, not control, so the
	// human can approve what the agent's action started.
	InputTypeEffectDecision = "effect_decision"
	// InputTypeDialogDecision answers one native JavaScript dialog. The id is
	// specific to one page attachment and only the attached human may answer.
	InputTypeDialogDecision = "dialog_decision"
)

const DialogType = "javascript_dialog"

// DialogMessage is sent when a native JavaScript dialog opens or closes.
// The page's message and default prompt are bounded before reaching the wire.
type DialogMessage struct {
	Type          string `json:"type"`
	Pending       bool   `json:"pending"`
	ID            string `json:"id,omitempty"`
	DialogType    string `json:"dialog_type,omitempty"`
	Message       string `json:"message,omitempty"`
	DefaultPrompt string `json:"default_prompt,omitempty"`
}

const DialogDecisionResultType = "dialog_decision_result"

type DialogDecisionResult struct {
	Type  string `json:"type"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// EffectDecisionResultType is the "type" of the TEXT frame that answers an
// effect_decision input.
const EffectDecisionResultType = "effect_decision_result"

// HeldEffectType announces the current requests paused by the browser guard.
// The screenshot remains a separate BINARY frame. An empty list clears prior
// offers, including when the guard is no longer available.
const HeldEffectType = "held_effect"

// HeldEffectMessage contains the site, method and bounded form field names for
// the attached viewer. It never carries a URL path, query, request body,
// headers or submitted field values.
type HeldEffectMessage struct {
	Type    string                          `json:"type"` // always "held_effect"
	Active  bool                            `json:"active"`
	Effects []effectguard.ViewerHeldRequest `json:"effects"`
}

// EffectDecisionResult answers one effect_decision. Error is a fixed code
// (unsupported, busy, no_viewer, unknown_effect, guard_unavailable,
// decision_failed), never a URL or browser text.
type EffectDecisionResult struct {
	Type     string `json:"type"` // always "effect_decision_result"
	OK       bool   `json:"ok"`
	EffectID string `json:"effect_id,omitempty"`
	Decision string `json:"decision,omitempty"`
	Error    string `json:"error,omitempty"`
}

// HeldEffectsType is the "type" of the TEXT frame that shows the attached
// viewer what each held request would send. The server sends it when the set
// changes, starting with the first held request.
const HeldEffectsType = "held_effects"

// HeldEffectsMessage lists the live held requests in a viewer-only form: the
// origin, the path with its query and the body fields, with credential values
// masked and every part bounded (see effectguard.Approval). It is sent only
// to the viewer connection; status and audit keep the origin-only summary.
type HeldEffectsMessage struct {
	Type    string                 `json:"type"` // always "held_effects"
	Effects []effectguard.Approval `json:"effects"`
}

// FileChooserType is the "type" of the TEXT frame that tells the viewer whether
// a file chooser is pending. A viewer with human control may also see staged
// files it can attach; a read-only AI-session offer lists no staged files.
// Pending is false when there is no verified chooser or Files is unavailable.
const FileChooserType = "file_chooser"

// StagedFileInfo is one staged file as the viewer sees it: name and size only.
type StagedFileInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// FileChooserMessage is the file_chooser frame.
type FileChooserMessage struct {
	Type          string           `json:"type"` // always "file_chooser"
	Pending       bool             `json:"pending"`
	BackendNodeID int              `json:"backend_node_id,omitempty"`
	ChooserID     uint64           `json:"chooser_id,omitempty"`
	TargetID      string           `json:"target_id,omitempty"`
	FrameURL      string           `json:"frame_url,omitempty"`
	FrameOrigin   string           `json:"frame_origin,omitempty"`
	Multiple      bool             `json:"multiple,omitempty"`
	Staged        []StagedFileInfo `json:"staged"`
}

// FileAttachResultType is the "type" of the TEXT frame that answers a
// file_attach input.
const FileAttachResultType = "file_attach_result"

// FileAttachResult answers one file_attach. Error is a fixed reason code
// (no_control, viewer_gone, files_disabled, no_pending_chooser, chooser_mismatch,
// invalid_staged_name, staged_file_unavailable, page_changed,
// session_unavailable, busy, attach_failed), never a path, URL or content.
// StagedName is echoed only on success.
type FileAttachResult struct {
	Type       string `json:"type"` // always "file_attach_result"
	OK         bool   `json:"ok"`
	StagedName string `json:"staged_name,omitempty"`
	Error      string `json:"error,omitempty"`
}

// TargetsType is the "type" of the TEXT frame that lists the session's open
// pages. The server sends it after init and again whenever the list or the
// active page changes. Binary frames always show the active page; a viewer
// that never reads this message still sees the right page.
const TargetsType = "targets"

// TargetInfo is one open page.
type TargetInfo struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	URL    string `json:"url,omitempty"`
	Active bool   `json:"active,omitempty"`
	// Refused marks a page the session's policy refuses. It is never active and
	// is not streamed; the viewer shows it as blocked.
	Refused  bool   `json:"refused,omitempty"`
	OpenedBy string `json:"opened_by,omitempty"`
}

// TargetsMessage lists the open pages. Targets keep the browser's order.
type TargetsMessage struct {
	Type    string       `json:"type"` // always "targets"
	Active  string       `json:"active"`
	Targets []TargetInfo `json:"targets"`
}

// InputMessage is a TEXT frame the viewer sends to drive the session. Unknown
// types are ignored by the server so the contract can grow without breaking old
// viewers.
//
// COORDINATE CONTRACT (mouse): X and Y are NORMALIZED to the range [0,1] against
// the streamed frame — X is the fraction from the left edge, Y from the top. The
// server multiplies them by the latest screencast frame's device dimensions to
// get CDP viewport CSS pixels. Sending normalized coords means the viewer never
// needs to know the capture resolution and a resize can never desync input from
// video. Values outside [0,1] are clamped.
type InputMessage struct {
	Type string `json:"type"`

	// Mouse fields (Type == "mouse").
	Event      string  `json:"event,omitempty"`      // CDP: mousePressed|mouseReleased|mouseMoved|mouseWheel
	X          float64 `json:"x,omitempty"`          // normalized [0,1] from left
	Y          float64 `json:"y,omitempty"`          // normalized [0,1] from top
	Button     string  `json:"button,omitempty"`     // none|left|middle|right|back|forward
	Buttons    int     `json:"buttons,omitempty"`    // CDP buttons bitmask
	ClickCount int     `json:"clickCount,omitempty"` // for pressed/released
	DeltaX     float64 `json:"deltaX,omitempty"`     // wheel
	DeltaY     float64 `json:"deltaY,omitempty"`     // wheel

	// Key fields (Type == "key").
	KeyEvent  string `json:"keyEvent,omitempty"`   // CDP: keyDown|keyUp|rawKeyDown|char
	Key       string `json:"key,omitempty"`        // DOM key, e.g. "a", "Enter"
	Code      string `json:"code,omitempty"`       // DOM code, e.g. "KeyA"
	Text      string `json:"text,omitempty"`       // literal text for keyDown/char or paste (up to 4 KiB)
	KeyCode   int    `json:"keyCode,omitempty"`    // windowsVirtualKeyCode
	Modifiers int    `json:"modifiers,omitempty"`  // CDP modifiers bitmask (alt=1,ctrl=2,meta=4,shift=8)
	Value     string `json:"value,omitempty"`      // native select option value (select only)
	ProbeID   string `json:"probe_id,omitempty"`   // viewer correlation for select_probe replies
	RequestID string `json:"request_id,omitempty"` // viewer correlation for selection_read replies
	Target    string `json:"target,omitempty"`     // page id for target_switch and target_close

	// File attach fields (Type == "file_attach").
	StagedName    string `json:"staged_name,omitempty"`     // a name from the last file_chooser frame
	BackendNodeID int    `json:"backend_node_id,omitempty"` // the pending chooser's node

	// Effect decision fields (Type == "effect_decision").
	EffectID string `json:"effect_id,omitempty"` // 32 hex characters from held_effects
	Decision string `json:"decision,omitempty"`  // allow or deny
	// Dialog decision fields (Type == "dialog_decision").
	DialogID   string `json:"dialog_id,omitempty"`
	PromptText string `json:"prompt_text,omitempty"`
}

func validEffectID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseInputMessage decodes a viewer TEXT frame. It returns ok=false when the
// frame is not valid JSON or carries no recognized type, so a malformed frame is
// dropped rather than fatal.
func parseInputMessage(data []byte) (InputMessage, bool) {
	var m InputMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return InputMessage{}, false
	}
	switch m.Type {
	case InputTypeMouse, InputTypeKey, InputTypeSelectProbe, InputTypeSelect:
	case InputTypeSelectionRead:
		if !validSelectionRequestID(m.RequestID) {
			return InputMessage{}, false
		}
	case InputTypePaste:
		if len(m.Text) == 0 || len(m.Text) > maxPasteTextBytes {
			return InputMessage{}, false
		}
	case InputTypeTargetSwitch, InputTypeTargetClose:
		if m.Target == "" || len(m.Target) > 128 {
			return InputMessage{}, false
		}
	case InputTypeFileAttach:
		if m.StagedName == "" || len(m.StagedName) > 128 || m.BackendNodeID <= 0 {
			return InputMessage{}, false
		}
	case InputTypeEffectDecision:
		if !validEffectID(m.EffectID) || (m.Decision != "allow" && m.Decision != "deny") {
			return InputMessage{}, false
		}
	case InputTypeDialogDecision:
		if !validEffectID(m.DialogID) || (m.Decision != "accept" && m.Decision != "dismiss") || len(m.PromptText) > 4096 {
			return InputMessage{}, false
		}
	default:
		return InputMessage{}, false
	}
	return m, true
}

func validSelectionRequestID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// clamp01 bounds v to [0,1] so an out-of-range coordinate never dispatches an
// off-screen or negative CDP event.
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
