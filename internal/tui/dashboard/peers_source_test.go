package dashboard

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/rivo/tview"
)

func peerSourceData(source string) StatusData {
	return StatusData{
		Connected:   true,
		PeersSource: source,
		Peers: []PeerInfo{
			{Hostname: "peer-a", IP: "100.64.0.2", Online: true, Protocol: "wg-v1-ts-pqh-v1"},
		},
	}
}

func renderStatusModel(t *testing.T, data StatusData) string {
	t.Helper()
	updated, _ := NewStatusModel(data, nil).Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	return updated.(StatusModel).View()
}

func TestStatusModelLabelsPeerProtocolSource(t *testing.T) {
	out := renderStatusModel(t, peerSourceData(PeersSourceWorker))
	if !strings.Contains(out, "wg-v1-ts-pqh-v1") || !strings.Contains(out, "worker sessions") {
		t.Fatalf("worker source must show value and label:\n%s", out)
	}
}

func TestStatusModelWithholdsLocalPeerProtocol(t *testing.T) {
	for _, source := range []string{PeersSourceLocal, ""} {
		out := renderStatusModel(t, peerSourceData(source))
		if strings.Contains(out, "wg-v1") {
			t.Fatalf("source %q: CLI's own protocol shown as the node's:\n%s", source, out)
		}
		if !strings.Contains(out, "no worker answered") {
			t.Fatalf("source %q: missing no-worker label:\n%s", source, out)
		}
	}
}

func tviewPeerCells(t *testing.T, data StatusData) (header, value string) {
	t.Helper()
	d := &TviewDashboard{data: data, peers: tview.NewTable()}
	d.updatePeers()
	return d.peers.GetCell(0, 5).Text, d.peers.GetCell(1, 5).Text
}

func TestTviewLabelsPeerProtocolSource(t *testing.T) {
	header, value := tviewPeerCells(t, peerSourceData(PeersSourceWorker))
	if !strings.Contains(header, "(worker)") || !strings.Contains(value, "wg-v1-ts-pqh-v1") {
		t.Fatalf("header=%q value=%q", header, value)
	}
}

func TestTviewWithholdsLocalPeerProtocol(t *testing.T) {
	header, value := tviewPeerCells(t, peerSourceData(PeersSourceLocal))
	if !strings.Contains(header, "no worker") {
		t.Fatalf("header = %q", header)
	}
	if strings.Contains(value, "wg-v1") {
		t.Fatalf("CLI's own protocol shown as the node's: %q", value)
	}
}
