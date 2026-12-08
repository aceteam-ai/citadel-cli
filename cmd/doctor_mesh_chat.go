// cmd/doctor_mesh_chat.go
//
// The `citadel doctor` MESH CHAT section: can this node serve a model to a mesh
// peer, and can a local process use a peer's model through this node. Both lines
// are informational (they never affect the exit code): a node that serves nothing
// or opens no client socket is a valid configuration.
//
// Serving is judged from the gateway facts the running `citadel work` persists
// (gateway-facts.json) plus a loopback probe of the recorded port, and worded as
// "recorded": the file outlives the worker, so a standalone doctor cannot prove a
// live mesh listener, only that one was started and something still answers.
// The client socket is judged from planMeshChatSocket, the same decision the
// worker makes, so doctor and worker cannot disagree.
package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/meshclient"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

type meshChatDoctorStatus struct {
	Serving string
	Client  string
	// Warn marks lines worth a [WARN] (a configured thing that is not working).
	ServingWarn bool
	ClientWarn  bool
	// HTTP has one line per configured loopback HTTP lane.
	HTTP []meshChatLine
}

// meshChatLine is one doctor line and whether it deserves a [WARN].
type meshChatLine struct {
	Text string
	Warn bool
}

// meshChatHTTPDoctor describes the configured client_http lanes. reason is why
// they cannot run on this machine (empty when they can, or none are configured).
// listeners reports the sockets listening for connections to the lane's loopback
// port, read from the kernel table, so a port held by another user is a warning
// instead of "listening". holder is the user id a healthy lane port is held by.
func meshChatHTTPDoctor(plans []meshChatHTTPPlan, reason string, holder meshChatLaneHolder, listeners func(port int) ([]meshclient.SocketEntry, error)) []meshChatLine {
	own := holder.UID
	if reason != "" {
		return []meshChatLine{{Text: "disabled: " + reason, Warn: true}}
	}
	var lines []meshChatLine
	for _, p := range plans {
		ids := make([]string, 0, len(p.UIDs))
		for _, u := range p.UIDs {
			ids = append(ids, strconv.FormatUint(uint64(u), 10))
		}
		model := "any model"
		if p.Model != "" {
			model = "model " + p.Model
		}
		head := fmt.Sprintf("127.0.0.1:%d -> %s (%s) for user id(s) %s", p.Port, p.Target, model, strings.Join(ids, ", "))
		rows, err := listeners(p.Port)
		var foreign []string
		seen := map[uint32]bool{}
		for _, r := range rows {
			if (holder.Unknown || r.UID != own) && !seen[r.UID] {
				seen[r.UID] = true
				foreign = append(foreign, strconv.FormatUint(uint64(r.UID), 10))
			}
		}
		switch {
		case err != nil:
			lines = append(lines, meshChatLine{Text: fmt.Sprintf("%s; cannot tell who holds the port (%v)", head, err), Warn: true})
		case len(foreign) > 0 && holder.Unknown:
			lines = append(lines, meshChatLine{Text: fmt.Sprintf("%s; port %d is held by user id(s) %s but this user cannot tell whether that is the worker's user (%s)", head, p.Port, strings.Join(foreign, ", "), holder.Source), Warn: true})
		case len(foreign) > 0:
			lines = append(lines, meshChatLine{Text: fmt.Sprintf("%s; WARNING port %d is held by user id(s) %s, not this node's user (%d, %s): requests to this lane would reach that process. Stop it and restart `citadel work`", head, p.Port, strings.Join(foreign, ", "), own, holder.Source), Warn: true})
		case len(rows) == 0:
			lines = append(lines, meshChatLine{Text: head + "; not listening yet (starts with `citadel work`)"})
		default:
			lines = append(lines, meshChatLine{Text: head + "; listening (held by this node's user)"})
		}
	}
	return lines
}

// meshChatLaneHolder is the user id a healthy lane port belongs to, and where
// that came from. Unknown means the worker's user could not be found because the
// node's state directory is not readable by whoever runs doctor (a root worker's
// owner-only directory): a listener on a lane port then cannot be judged.
type meshChatLaneHolder struct {
	UID     uint32
	Source  string
	Unknown bool
}

// meshChatLaneHolderFor decides whose listener on a lane port is the node's own.
// The lane is served by the running worker, which can run as another user than
// whoever runs doctor (a system unit as root, say), so the worker's user is used
// when it can be found: the owner of the process holding the worker lock, else the
// owner of the lock file itself (the user that created it). A lock file that exists
// but cannot be read by this user leaves the answer unknown, not the doctor's own
// uid, which would flag the worker's own listener. With no worker lock at all it
// falls back to the user running doctor, correct when doctor is run as the node's
// user.
func meshChatLaneHolderFor(stateDir string, doctorUID uint32, held func(string) (bool, int), ownerOf func(pid int) (uint32, bool), fileOwner func(path string) (uint32, error)) meshChatLaneHolder {
	if ok, pid := held(stateDir); ok && pid > 0 {
		if uid, found := ownerOf(pid); found {
			return meshChatLaneHolder{UID: uid, Source: "the running worker's user"}
		}
	}
	switch uid, err := fileOwner(worklock.LockPathForStateDir(stateDir)); {
	case err == nil:
		return meshChatLaneHolder{UID: uid, Source: "the user that owns the worker lock"}
	case errors.Is(err, fs.ErrPermission):
		return meshChatLaneHolder{UID: doctorUID, Source: "unknown: the node's state directory is not readable by this user, so the worker's user cannot be found; run doctor as the node's user or as root", Unknown: true}
	}
	return meshChatLaneHolder{UID: doctorUID, Source: "the user running doctor; no worker lock was found, so run doctor as the node's user"}
}

func meshChatDoctorFrom(facts gatewayFacts, haveFacts bool, listening func(port int) bool, plan meshChatSocketPlan, socketPresent func(path string) bool) *meshChatDoctorStatus {
	st := &meshChatDoctorStatus{}
	switch {
	case !haveFacts:
		st.Serving = "this node does not serve mesh chat: no gateway has been recorded (start it with `citadel work --gateway`; peers' calls are metered here)"
	case facts.MeshIP == "":
		st.Serving = "the last recorded gateway had no mesh listener, so peers cannot reach it; check that the node is connected and restart `citadel work --gateway`"
		st.ServingWarn = true
	case !listening(facts.Port):
		st.Serving = fmt.Sprintf("a gateway on the mesh listener (port %d) was recorded, but nothing answers on this machine now; `citadel work --gateway` is probably not running", facts.Port)
		st.ServingWarn = true
	default:
		st.Serving = fmt.Sprintf("serves mesh chat: gateway on the mesh listener, port %d (as last recorded); calls from verified peers are metered into the usage outbox", facts.Port)
	}

	switch {
	case plan.Reason != "":
		st.Client = "client socket disabled: " + plan.Reason
		st.ClientWarn = true
	case !plan.Enabled:
		st.Client = "client socket not enabled (deny by default; list local user ids in client_socket_uids in mesh-chat.yaml to enable it)"
	default:
		ids := make([]string, 0, len(plan.UIDs))
		for _, u := range plan.UIDs {
			ids = append(ids, strconv.FormatUint(uint64(u), 10))
		}
		state := "not present yet (starts with `citadel work`)"
		if socketPresent(plan.Path) {
			state = "present"
		}
		st.Client = fmt.Sprintf("client socket enabled at %s for user id(s) %s; socket %s", plan.Path, strings.Join(ids, ", "), state)
	}
	return st
}

func renderMeshChatDoctor(w io.Writer, st *meshChatDoctorStatus) {
	if st == nil {
		return
	}
	headerColor.Fprintln(w, "\nMESH CHAT")
	fmt.Fprintln(w, faintColor.Sprint("  (informational: does not affect exit code)"))
	label := func(warn bool) string {
		if warn {
			return warnColor.Sprint("[WARN]")
		}
		return "[INFO]"
	}
	fmt.Fprintf(w, "  %s serving: %s\n", label(st.ServingWarn), st.Serving)
	fmt.Fprintf(w, "  %s caller client: %s\n", label(st.ClientWarn), st.Client)
	for _, l := range st.HTTP {
		fmt.Fprintf(w, "  %s client HTTP: %s\n", label(l.Warn), l.Text)
	}
}

func loopbackListening(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 400*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func socketExists(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode()&os.ModeSocket != 0
}

// currentMeshChatDoctor reads the real node state. The config dir is the
// machine-convergent node config dir, the same one the worker reads.
func currentMeshChatDoctor() *meshChatDoctorStatus {
	facts, ok := readGatewayFacts()
	plan := planMeshChatSocket(network.GetNodeConfigDir(), meshclient.Supported)
	st := meshChatDoctorFrom(facts, ok, loopbackListening, plan, socketExists)
	httpPlans, reason := planMeshChatHTTP(network.GetNodeConfigDir(), meshclient.Supported)
	// A refused file is already reported on the client socket line.
	if plan.Reason != "" {
		reason = ""
	}
	holder := meshChatLaneHolderFor(network.GetStateDir(), uint32(os.Getuid()), worklock.IsHeld, processOwnerUID, fileOwnerUID)
	st.HTTP = meshChatHTTPDoctor(httpPlans, reason, holder, func(port int) ([]meshclient.SocketEntry, error) {
		return meshclient.LoopbackListeners(meshclient.ProcSocketTable{}, uint16(port))
	})
	return st
}
