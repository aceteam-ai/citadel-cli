package dashboard

import (
	"strings"
	"testing"
	"time"

	"github.com/rivo/tview"
)

func TestDashboardShowsPersistentBackendRefusal(t *testing.T) {
	data := StatusData{
		NodeName:                   "refused-node",
		NodeID:                     "758",
		Connected:                  true,
		Version:                    "2.260.0",
		BackendState:               "down",
		BackendLastSuccessAt:       time.Now().Add(-582 * time.Hour),
		BackendFailureSince:        time.Now().Add(-582 * time.Hour),
		BackendLastAttemptAt:       time.Now().Add(-10 * time.Second),
		BackendConsecutiveFailures: 500,
		BackendLastError:           "POST /api/fabric/redis/streams/add request denied (HTTP 403)",
	}

	m := StatusModel{data: data, width: 100, height: 80}
	view := m.View()
	for _, want := range []string{"BACKEND REFUSING HEARTBEATS", "HTTP 403", "revoked or unverified device credential", "citadel logout && citadel init"} {
		if !strings.Contains(view, want) {
			t.Fatalf("dashboard missing %q:\n%s", want, view)
		}
	}

	d := TviewDashboard{data: data, nodeInfo: tview.NewTextView(), header: tview.NewTextView(), mainFlex: tview.NewFlex()}
	d.updateHeader()
	d.updateNodeInfo()
	header := d.header.GetText(true)
	for _, want := range []string{"BACKEND REFUSING HEARTBEATS", "citadel logout && citadel init"} {
		if !strings.Contains(header, want) {
			t.Fatalf("TUI header missing %q: %s", want, header)
		}
	}
	if node := d.nodeInfo.GetText(true); !strings.Contains(node, "Node ID") || !strings.Contains(node, "758") {
		t.Fatalf("TUI node panel missing node ID: %s", node)
	}
}

// TestDashboardNoRefusalAfterIdleRestart pins that the dashboard measures the
// one-hour rule from the current failure run: an old last success plus a
// seconds-old run of two 403s (worker restarted after idle) shows no headline.
func TestDashboardNoRefusalAfterIdleRestart(t *testing.T) {
	data := StatusData{
		BackendState:               "down",
		BackendLastSuccessAt:       time.Now().Add(-72 * time.Hour),
		BackendFailureSince:        time.Now().Add(-40 * time.Second),
		BackendLastAttemptAt:       time.Now().Add(-10 * time.Second),
		BackendConsecutiveFailures: 2,
		BackendLastError:           "POST /api/fabric/redis/streams/add request denied (HTTP 403)",
	}
	if got, ok := backendRefusalFor(data); ok {
		t.Fatalf("backendRefusalFor() = %+v, want no refusal after an idle restart", got)
	}
}
