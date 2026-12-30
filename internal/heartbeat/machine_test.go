package heartbeat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/machineclone"
)

// TestStatusMessageMachineBlock pins the clone-detection wire shape
// (citadel-cli#2432): present under "machine" when supplied, absent otherwise.
func TestStatusMessageMachineBlock(t *testing.T) {
	without, err := json.Marshal(StatusMessage{NodeID: "n"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(without), `"machine"`) {
		t.Fatalf("machine block present without a report: %s", without)
	}

	msg := StatusMessage{NodeID: "n", Machine: &machineclone.Report{
		Fingerprint: "sha256:ab", InstanceID: "inst", Enrollment: machineclone.StateMismatch,
		CloneSuspected: true, Reasons: []string{"hardware UUID differs"},
	}}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Machine map[string]any `json:"machine"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	m := decoded.Machine
	if m["fingerprint"] != "sha256:ab" || m["instance_id"] != "inst" || m["enrollment"] != "mismatch" || m["clone_suspected"] != true {
		t.Fatalf("machine block = %v", m)
	}
}
