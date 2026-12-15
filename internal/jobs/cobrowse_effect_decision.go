package jobs

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// CobrowseEffectDecisionJob is dispatched only by the platform's operator
// approval route. It is separate from COBROWSE_SESSION so an agent action
// cannot claim to be a human approval by setting a payload field.
const CobrowseEffectDecisionJob = "COBROWSE_EFFECT_DECISION"

type CobrowseEffectDecisionHandler struct {
	NodeID  string
	OrgID   string
	Manager *platform.CobrowseSessionManager
}

func (h *CobrowseEffectDecisionHandler) Execute(_ JobContext, job *nexus.Job) ([]byte, error) {
	if job == nil || job.Type != CobrowseEffectDecisionJob || h.NodeID == "" || h.OrgID == "" {
		return nil, errors.New("effect decision unavailable on this node")
	}
	queue := "jobs:v1:shell:org_" + h.OrgID + ":node:" + h.NodeID
	if job.SourceQueue != queue {
		return nil, errors.New("effect decision requires the node's own job stream")
	}
	id, effectID := job.Payload["session_id"], job.Payload["effect_id"]
	choice := job.Payload["decision"]
	if id == "" || effectID == "" || (choice != "allow" && choice != "deny") {
		return nil, fmt.Errorf("effect decision requires session_id, effect_id and allow or deny")
	}
	if raw, err := hex.DecodeString(effectID); err != nil || len(raw) != 16 {
		return nil, errors.New("effect decision requires a valid effect_id")
	}
	mgr := h.Manager
	if mgr == nil {
		mgr = platform.GetCobrowseSessionManager()
	}
	if err := mgr.DecideEffect(id, effectID, choice == "allow"); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"resolved": effectID, "decision": choice})
}
