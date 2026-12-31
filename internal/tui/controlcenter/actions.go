// Package controlcenter provides action implementations for the Control Center TUI.
package controlcenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/recommend"
	"github.com/aceteam-ai/citadel-cli/internal/ui"
)

// showListModal displays a modal with a list of items and calls onSelect when one is chosen.
func (cc *ControlCenter) showListModal(title string, items []string, onSelect func(selected string)) {
	if len(items) == 0 {
		cc.AddActivity("warning", "No items available")
		return
	}

	cc.inModal = true

	list := tview.NewList()
	list.SetBorder(true).SetTitle(" " + title + " ")

	for i, item := range items {
		idx := i
		itemCopy := item
		list.AddItem(item, "", rune('a'+idx), func() {
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.app.SetFocus(cc.servicesView)
			if onSelect != nil {
				onSelect(itemCopy)
			}
		})
	}

	// Add cancel option
	list.AddItem("Cancel", "", 'q', func() {
		cc.inModal = false
		cc.app.SetRoot(cc.rootView, true)
		cc.app.SetFocus(cc.servicesView)
	})

	// Handle escape key
	list.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEsc {
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.app.SetFocus(cc.servicesView)
			return nil
		}
		return event
	})

	cc.app.SetRoot(list, true)
	cc.app.SetFocus(list)
}

// showInfoModal displays an info modal with the given content.
func (cc *ControlCenter) showInfoModal(title, content string) {
	cc.showInfoModalView(title, content)
}

// showInfoModalView is showInfoModal for callers that need the TextView to
// update asynchronously (the node view fetches sharing after opening).
func (cc *ControlCenter) showInfoModalView(title, content string) *tview.TextView {
	cc.inModal = true

	textView := tview.NewTextView().
		SetDynamicColors(true).
		SetText(content)
	textView.SetBorder(true).SetTitle(" " + title + " ")

	textView.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		cc.inModal = false
		cc.app.SetRoot(cc.rootView, true)
		cc.app.SetFocus(cc.servicesView)
		return nil
	})

	cc.app.SetRoot(textView, true)
	cc.app.SetFocus(textView)
	return textView
}

// showServiceDetailModal displays a modal with service details and actions
func (cc *ControlCenter) showServiceDetailModal() {
	svcName := cc.getSelectedServiceName()
	if svcName == "" {
		cc.AddActivity("info", "No service selected")
		return
	}

	cc.inModal = true

	// Find service info
	var svcInfo *ServiceInfo
	for i := range cc.data.Services {
		if cc.data.Services[i].Name == svcName {
			svcInfo = &cc.data.Services[i]
			break
		}
	}

	if svcInfo == nil {
		cc.inModal = false
		cc.AddActivity("error", "Service not found")
		return
	}

	// Build content
	updateContent := func(svc *ServiceInfo) string {
		var sb strings.Builder

		sb.WriteString(fmt.Sprintf("[yellow::b]Service: %s[-:-:-]\n\n", svc.Name))

		// Status with icon
		switch svc.Status {
		case "running":
			sb.WriteString(fmt.Sprintf("[green]%s Status: running[-]\n", Glyph(MarkerActive)))
		case "stopped":
			sb.WriteString(fmt.Sprintf("[gray]%s Status: stopped[-]\n", Glyph(MarkerInactive)))
		case "error":
			sb.WriteString(fmt.Sprintf("[red]%s Status: error[-]\n", Glyph(MarkerError)))
		default:
			sb.WriteString(fmt.Sprintf("[yellow]? Status: %s[-]\n", svc.Status))
		}

		// Uptime
		if svc.Uptime != "" {
			sb.WriteString(fmt.Sprintf("[yellow]Uptime:[-] %s\n", svc.Uptime))
		}

		// Detected-unmanaged marker (citadel #657): this row is an inference
		// engine running on the node that citadel did not start (not in
		// citadel.yaml `services:`), so citadel has no compose file to act on
		// and start/stop/restart from here is disabled.
		if !svc.Managed {
			sb.WriteString("[cyan]Detected, unmanaged[-] — citadel did not start this engine\n")
			if len(svc.Models) > 0 {
				sb.WriteString(fmt.Sprintf("[yellow]Serving:[-] %s\n", strings.Join(svc.Models, ", ")))
			}
		}

		// Container info if running (get via docker inspect)
		if svc.Status == "running" && cc.getServiceDetailFn != nil {
			if detail := cc.getServiceDetailFn(svc.Name); detail != nil {
				if detail.ContainerID != "" {
					sb.WriteString(fmt.Sprintf("[yellow]Container:[-] %s\n", detail.ContainerID))
				}
				if detail.Image != "" {
					sb.WriteString(fmt.Sprintf("[yellow]Image:[-] %s\n", detail.Image))
				}
				if detail.ComposePath != "" {
					sb.WriteString(fmt.Sprintf("[yellow]Compose:[-] %s\n", detail.ComposePath))
				}
				if len(detail.Ports) > 0 {
					sb.WriteString(fmt.Sprintf("[yellow]Ports:[-] %s\n", strings.Join(detail.Ports, ", ")))
				}
			}
		}

		// Actions hint
		sb.WriteString("\n[gray]─────────────────────────────────────────[-]\n")
		switch {
		case !svc.Managed:
			sb.WriteString("[gray]No actions available for a detected/unmanaged engine  │  Esc Close[-]")
		case svc.Status == "running":
			sb.WriteString("[yellow]X[-] Stop  │  [yellow]R[-] Restart  │  [yellow]L[-] Logs  │  [gray]Esc[-] Close")
		default:
			sb.WriteString("[yellow]S[-] Start  │  [yellow]L[-] Logs  │  [gray]Esc[-] Close")
		}

		return sb.String()
	}

	textView := tview.NewTextView().
		SetDynamicColors(true).
		SetScrollable(true)
	textView.SetText(updateContent(svcInfo))
	textView.SetBorder(true).SetTitle(fmt.Sprintf(" %s ", svcName))

	closeModal := func() {
		cc.inModal = false
		cc.app.SetRoot(cc.rootView, true)
		cc.updatePaneFocus()
	}

	textView.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Key() {
		case tcell.KeyEsc:
			closeModal()
			return nil
		case tcell.KeyRune:
			// A detected/unmanaged row (citadel #657) has no compose file or
			// container name citadel owns, so every action here is a no-op by
			// design — see the "No actions available" hint above.
			if !svcInfo.Managed {
				return nil
			}
			switch event.Rune() {
			case 's', 'S':
				if svcInfo.Status != "running" {
					closeModal()
					cc.startSelectedService()
				}
				return nil
			case 'x', 'X':
				if svcInfo.Status == "running" {
					closeModal()
					cc.stopSelectedService()
				}
				return nil
			case 'r', 'R':
				if svcInfo.Status == "running" {
					closeModal()
					cc.restartSelectedService()
				}
				return nil
			case 'l', 'L':
				closeModal()
				cc.showServiceLogs(svcName)
				return nil
			}
		}
		return event
	})

	cc.app.SetRoot(textView, true)
	cc.app.SetFocus(textView)
}

// showAddServiceModal shows available services to add with recommendations (Action 1)
func (cc *ControlCenter) showAddServiceModal() {
	if cc.getServicesFn == nil {
		cc.AddActivity("error", "Service management not available")
		return
	}

	available := cc.getServicesFn()
	if len(available) == 0 {
		cc.AddActivity("warning", "No services available to add")
		return
	}

	// Filter out already configured services
	var configured map[string]bool
	if cc.getConfiguredFn != nil {
		configuredList := cc.getConfiguredFn()
		configured = make(map[string]bool, len(configuredList))
		for _, svc := range configuredList {
			configured[svc] = true
		}
	}

	var toAdd []string
	for _, svc := range available {
		if configured == nil || !configured[svc] {
			toAdd = append(toAdd, svc)
		}
	}

	if len(toAdd) == 0 {
		cc.AddActivity("info", "All available services are already configured")
		return
	}

	// Get recommendations for hardware-based sorting
	recommendations := recommend.GetRecommendations()
	recMap := make(map[string]recommend.ServiceRecommendation)
	for _, rec := range recommendations {
		recMap[rec.Service] = rec
	}

	// Build display items with recommendations
	var items []serviceItem
	for _, svc := range toAdd {
		item := serviceItem{name: svc}
		if rec, ok := recMap[svc]; ok {
			item.recommended = rec.Recommended
			item.reason = rec.Reason
		}
		items = append(items, item)
	}

	// Sort: recommended first
	for i := 0; i < len(items); i++ {
		for j := i + 1; j < len(items); j++ {
			if !items[i].recommended && items[j].recommended {
				items[i], items[j] = items[j], items[i]
			}
		}
	}

	// Show custom modal with recommendations
	cc.showServiceListModal(items, func(selected string) {
		if cc.addServiceFn == nil {
			cc.AddActivity("error", "Cannot add service: no handler configured")
			return
		}

		go func() {
			cc.AddActivity("info", fmt.Sprintf("Adding service: %s...", selected))
			if err := cc.addServiceFn(selected); err != nil {
				cc.AddActivity("error", fmt.Sprintf("Failed to add %s: %v", selected, err))
			} else {
				cc.AddActivity("success", fmt.Sprintf("Service %s added", selected))
				cc.refresh()
			}
		}()
	})
}

// serviceItem represents a service with recommendation info
type serviceItem struct {
	name        string
	recommended bool
	reason      string
}

// showServiceListModal displays a list of services with recommendations
func (cc *ControlCenter) showServiceListModal(items []serviceItem, onSelect func(selected string)) {
	cc.inModal = true

	list := tview.NewList()
	list.SetBorder(true).SetTitle(" Add Service ")
	list.SetHighlightFullLine(true)
	list.SetSelectedBackgroundColor(tcell.ColorDarkCyan)

	for _, item := range items {
		label := item.name
		if item.recommended {
			label = fmt.Sprintf("[green]%s (Recommended)[-]", item.name)
		}
		secondary := ""
		if item.reason != "" {
			secondary = fmt.Sprintf("[gray]%s[-]", item.reason)
		}
		name := item.name // capture for closure
		list.AddItem(label, secondary, 0, func() {
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.updatePaneFocus()
			onSelect(name)
		})
	}

	list.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEsc {
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.updatePaneFocus()
			return nil
		}
		return event
	})

	cc.app.SetRoot(list, true)
	cc.app.SetFocus(list)
}

// showExposePortModal shows a form to expose a local port (Action 2)
func (cc *ControlCenter) showExposePortModal() {
	if !cc.data.Connected {
		cc.AddActivity("error", "Not connected to AceTeam Network - press 0 to connect")
		return
	}

	cc.inModal = true

	// Use a simple input field approach instead of Form widget
	portInput := tview.NewInputField().
		SetLabel("Local Port: ").
		SetFieldWidth(10).
		SetAcceptanceFunc(tview.InputFieldInteger)

	descInput := tview.NewInputField().
		SetLabel("Description: ").
		SetFieldWidth(30)

	// Create a flex layout
	formFlex := tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(nil, 1, 0, false).
		AddItem(portInput, 1, 0, true).
		AddItem(nil, 1, 0, false).
		AddItem(descInput, 1, 0, false).
		AddItem(nil, 1, 0, false).
		AddItem(tview.NewTextView().SetText("[yellow]Tab[-] switch field  [yellow]Enter[-] expose  [yellow]Esc[-] cancel").SetDynamicColors(true).SetTextAlign(tview.AlignCenter), 1, 0, false)

	formFlex.SetBorder(true).SetTitle(" Expose Port ")

	// Center the form
	centered := tview.NewFlex().
		AddItem(nil, 0, 1, false).
		AddItem(tview.NewFlex().SetDirection(tview.FlexRow).
			AddItem(nil, 0, 1, false).
			AddItem(formFlex, 10, 0, true).
			AddItem(nil, 0, 1, false), 50, 0, true).
		AddItem(nil, 0, 1, false)

	currentField := 0 // 0 = port, 1 = description

	closeModal := func() {
		cc.inModal = false
		cc.app.SetRoot(cc.rootView, true)
		cc.updatePaneFocus()
	}

	submitForm := func() {
		portStr := portInput.GetText()
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			cc.AddActivity("error", "Invalid port number (1-65535)")
			return
		}

		description := descInput.GetText()
		closeModal()
		go cc.exposePort(port, description)
	}

	// Input handling for both fields
	handleInput := func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Key() {
		case tcell.KeyEsc:
			closeModal()
			return nil
		case tcell.KeyEnter:
			submitForm()
			return nil
		case tcell.KeyTab, tcell.KeyDown:
			if currentField == 0 {
				currentField = 1
				cc.app.SetFocus(descInput)
			} else {
				currentField = 0
				cc.app.SetFocus(portInput)
			}
			return nil
		case tcell.KeyBacktab, tcell.KeyUp:
			if currentField == 1 {
				currentField = 0
				cc.app.SetFocus(portInput)
			} else {
				currentField = 1
				cc.app.SetFocus(descInput)
			}
			return nil
		}
		return event
	}

	portInput.SetInputCapture(handleInput)
	descInput.SetInputCapture(handleInput)

	cc.app.SetRoot(centered, true)
	cc.app.SetFocus(portInput)
}

// exposePort creates a listener on the AceTeam network for the given port.
func (cc *ControlCenter) exposePort(port int, description string) {
	cc.AddActivity("info", fmt.Sprintf("Exposing port %d...", port))

	// Create a listener on the network, bound to the explicit assigned VPN IP
	// (not ":port") so peers dialing <vpn_ip>:port are matched by tsnet.
	// See network.ListenVPN and issue #286.
	listener, vpnIP, err := network.ListenVPN("tcp", fmt.Sprintf("%d", port))
	if err != nil {
		cc.AddActivity("error", fmt.Sprintf("Failed to expose port %d: %v", port, err))
		return
	}
	cc.AddActivity("info", fmt.Sprintf("Port %d exposed on %s", port, vpnIP))

	// Track the forward
	forward := PortForward{
		LocalPort:   port,
		Description: description,
		Listener:    listener,
		StartedAt:   time.Now(),
	}
	cc.activeForwards = append(cc.activeForwards, forward)

	desc := description
	if desc == "" {
		desc = "port forward"
	}
	cc.AddActivity("success", fmt.Sprintf("Port %d exposed (%s)", port, desc))

	// Start accepting connections and forwarding to local port
	go cc.handlePortForward(listener, port)
}

// handlePortForward accepts connections on the network listener and forwards to localhost.
func (cc *ControlCenter) handlePortForward(listener net.Listener, localPort int) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			// Listener was closed
			return
		}

		go func(c net.Conn) {
			defer c.Close()

			// Connect to local port
			localConn, err := net.Dial("tcp", fmt.Sprintf("localhost:%d", localPort))
			if err != nil {
				cc.AddActivity("warning", fmt.Sprintf("Failed to connect to localhost:%d", localPort))
				return
			}
			defer localConn.Close()

			// Bidirectional copy
			done := make(chan struct{})
			go func() {
				copyData(localConn, c)
				done <- struct{}{}
			}()
			copyData(c, localConn)
			<-done
		}(conn)
	}
}

// copyData copies data between connections (helper for port forwarding).
func copyData(dst, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// showPortForwardsModal shows active port forwards (Action 3)
func (cc *ControlCenter) showPortForwardsModal() {
	if len(cc.activeForwards) == 0 {
		cc.AddActivity("info", "No active port forwards")
		return
	}

	cc.inModal = true

	table := tview.NewTable().
		SetBorders(false).
		SetSelectable(true, false).
		SetFixed(1, 0)
	table.SetBorder(true).SetTitle(" Port Forwards (d=delete, Esc=close) ")

	// Header
	headers := []string{"PORT", "DESCRIPTION", "STARTED", "DURATION"}
	for i, h := range headers {
		cell := tview.NewTableCell("[yellow::b]" + h + "[-:-:-]").SetSelectable(false)
		table.SetCell(0, i, cell)
	}

	// Rows
	for i, fwd := range cc.activeForwards {
		row := i + 1
		table.SetCell(row, 0, tview.NewTableCell(fmt.Sprintf("%d", fwd.LocalPort)))

		desc := fwd.Description
		if desc == "" {
			desc = "-"
		}
		table.SetCell(row, 1, tview.NewTableCell(desc))
		table.SetCell(row, 2, tview.NewTableCell(fwd.StartedAt.Format("15:04:05")))
		table.SetCell(row, 3, tview.NewTableCell(formatDuration(time.Since(fwd.StartedAt))))
	}

	table.Select(1, 0)

	table.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Key() {
		case tcell.KeyEsc:
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.app.SetFocus(cc.servicesView)
			return nil
		case tcell.KeyRune:
			if event.Rune() == 'd' || event.Rune() == 'D' {
				row, _ := table.GetSelection()
				if row > 0 && row <= len(cc.activeForwards) {
					idx := row - 1
					fwd := cc.activeForwards[idx]

					// Close the listener
					if listener, ok := fwd.Listener.(net.Listener); ok {
						listener.Close()
					}

					// Remove from list
					cc.activeForwards = append(cc.activeForwards[:idx], cc.activeForwards[idx+1:]...)
					cc.AddActivity("info", fmt.Sprintf("Closed port forward on port %d", fwd.LocalPort))

					// Refresh the modal or close if empty
					if len(cc.activeForwards) == 0 {
						cc.inModal = false
						cc.app.SetRoot(cc.rootView, true)
						cc.app.SetFocus(cc.servicesView)
					} else {
						cc.showPortForwardsModal()
					}
				}
				return nil
			}
		}
		return event
	})

	cc.app.SetRoot(table, true)
	cc.app.SetFocus(table)
}

// formatDuration formats a duration for display.
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}

// showSSHAccessModal shows SSH access status and instructions (Action 4)
func (cc *ControlCenter) showSSHAccessModal() {
	var sb strings.Builder

	// Check if SSH server is running locally
	sshRunning := isSSHServerRunning()

	if sshRunning {
		sb.WriteString("[green::b]SSH Status: Enabled[-:-:-]\n\n")
	} else {
		sb.WriteString("[yellow::b]SSH Status: Not Running[-:-:-]\n\n")
	}

	if cc.data.Connected && cc.data.NodeIP != "" {
		sb.WriteString("[yellow]Your node is accessible via:[-]\n")
		sb.WriteString(fmt.Sprintf("  [white]ssh user@%s[-]\n\n", cc.data.NodeIP))
	} else if !cc.data.Connected {
		sb.WriteString("[gray]Connect to AceTeam Network to enable remote SSH access.[-]\n\n")
	}

	if !sshRunning {
		sb.WriteString("[yellow]To enable SSH access:[-]\n")
		switch runtime.GOOS {
		case "linux":
			sb.WriteString("  [gray]sudo apt install openssh-server[-]\n")
			sb.WriteString("  [gray]sudo systemctl enable --now ssh[-]\n")
		case "darwin":
			sb.WriteString("  [gray]System Preferences > Sharing > Remote Login[-]\n")
		case "windows":
			sb.WriteString("  [gray]Settings > Apps > Optional Features > OpenSSH Server[-]\n")
		}
	}

	sb.WriteString("\n[gray]Press any key to close[-]")

	cc.showInfoModal("SSH Access", sb.String())
}

// isSSHServerRunning checks if an SSH server is listening on port 22.
func isSSHServerRunning() bool {
	conn, err := net.DialTimeout("tcp", "localhost:22", 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// pingPeers pings all peers and logs the results (Action 5)
func (cc *ControlCenter) pingPeers() {
	if !cc.data.Connected {
		cc.AddActivity("error", "Not connected to AceTeam Network - press 0 to connect")
		return
	}

	go func() {
		cc.AddActivity("info", "Pinging peers...")

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		peers, err := network.GetGlobalPeers(ctx)
		if err != nil {
			cc.AddActivity("error", fmt.Sprintf("Failed to get peers: %v", err))
			return
		}

		if len(peers) == 0 {
			cc.AddActivity("info", "No peers to ping")
			return
		}

		for _, peer := range peers {
			if !peer.Online || peer.IP == "" {
				continue
			}

			latency, connType, relay, err := network.PingPeer(ctx, peer.IP)
			if err != nil {
				cc.AddActivity("warning", fmt.Sprintf("%s: unreachable", peer.Hostname))
				continue
			}

			connInfo := connType
			if relay != "" {
				connInfo = fmt.Sprintf("relay via %s", relay)
			}

			cc.AddActivity("success", fmt.Sprintf("%s: %.1fms (%s)", peer.Hostname, latency, connInfo))
		}

		cc.AddActivity("info", "Ping complete")
	}()
}

// showSystemServiceModal shows system service install/uninstall options.
func (cc *ControlCenter) showSystemServiceModal() {
	cc.inModal = true

	installed := isServiceInstalled()

	if installed {
		modal := tview.NewModal().
			SetText("[green::b]Citadel is installed as a system service[-:-:-]\n\nIt will start automatically on boot and run in the background.\n\nWould you like to uninstall it?").
			AddButtons([]string{"Close", "Uninstall"}).
			SetDoneFunc(func(buttonIndex int, buttonLabel string) {
				cc.inModal = false
				if buttonLabel == "Uninstall" {
					go cc.executeServiceUninstall()
				}
				cc.app.SetRoot(cc.rootView, true)
				cc.updatePaneFocus()
			})

		cc.app.SetRoot(modal, true)
		cc.app.SetFocus(modal)
		return
	}

	var description string
	switch runtime.GOOS {
	case "linux":
		description = "This will create a systemd service that starts Citadel on boot."
	case "darwin":
		description = "This will create a launchd service that starts Citadel on boot."
	case "windows":
		description = "This will create a Windows Service that starts Citadel on boot.\n\nNote: Requires Administrator privileges."
	default:
		cc.inModal = false
		cc.AddActivity("warning", "System service installation not supported on this platform")
		return
	}

	modal := tview.NewModal().
		SetText(fmt.Sprintf("[yellow::b]Install Citadel as a system service?[-:-:-]\n\n%s\n\nThis will keep Citadel running in the background.", description)).
		AddButtons([]string{"Cancel", "Install Now"}).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			cc.inModal = false
			if buttonLabel == "Install Now" {
				go cc.executeServiceInstall()
			}
			cc.app.SetRoot(cc.rootView, true)
			cc.updatePaneFocus()
		})

	cc.app.SetRoot(modal, true)
	cc.app.SetFocus(modal)
}

// executeServiceUninstall runs the service uninstall command
func (cc *ControlCenter) executeServiceUninstall() {
	cc.AddActivity("info", "Uninstalling Citadel service...")

	exePath, err := os.Executable()
	if err != nil {
		cc.AddActivity("error", fmt.Sprintf("Failed to find executable: %v", err))
		return
	}

	argv := serviceCommandArgv(runtime.GOOS, exePath, "uninstall", platform.IsRoot())
	if argv == nil {
		cc.AddActivity("error", "Platform not supported")
		return
	}

	output, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		cc.AddActivity("error", fmt.Sprintf("Uninstall failed: %v", err))
		for _, line := range commandFailureLines(output) {
			cc.AddActivity("error", line)
		}
		return
	}

	cc.AddActivity("success", "Citadel service uninstalled")
}

// executeServiceInstall runs the service installation command
func (cc *ControlCenter) executeServiceInstall() {
	cc.AddActivity("info", "Installing Citadel service...")

	// Find citadel binary path
	exePath, err := os.Executable()
	if err != nil {
		cc.AddActivity("error", fmt.Sprintf("Failed to find executable: %v", err))
		return
	}

	argv := serviceCommandArgv(runtime.GOOS, exePath, "install", platform.IsRoot())
	if argv == nil {
		cc.AddActivity("error", "Platform not supported")
		return
	}

	output, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		cc.AddActivity("error", fmt.Sprintf("Install failed: %v", err))
		for _, line := range commandFailureLines(output) {
			cc.AddActivity("error", line)
		}
		return
	}

	cc.AddActivity("success", "Citadel service installed successfully")
	cc.AddActivity("info", "Service will start automatically on boot")
}

// serviceCommandArgv builds the argv the Control Center runs for
// `citadel service install|uninstall` (#1501). On Linux the Control Center
// installs the system unit, so install always carries --system: a root TUI
// runs the binary directly and a non-root one goes through sudo. Without
// --system an elevated install could pick a user unit root cannot load.
// Returns nil on an unsupported platform.
func serviceCommandArgv(goos, exePath, verb string, isRoot bool) []string {
	switch goos {
	case "linux":
		argv := []string{exePath, "service", verb}
		if verb == "install" {
			argv = append(argv, "--system")
		}
		if isRoot {
			return argv
		}
		return append([]string{"sudo"}, argv...)
	case "darwin", "windows":
		return []string{exePath, "service", verb}
	}
	return nil
}

// maxFailureLines bounds how much of a failed command's output reaches the
// activity log.
const maxFailureLines = 12

// commandFailureLines returns the trailing non-empty lines of a failed
// command's combined output. The cause is usually printed last, after
// progress lines such as "Created unit file", so logging only the first line
// can hide it (#1501).
func commandFailureLines(output []byte) []string {
	var lines []string
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > maxFailureLines {
		lines = lines[len(lines)-maxFailureLines:]
	}
	return lines
}

// isServiceInstalled checks if citadel is installed as a system service.
func isServiceInstalled() bool {
	switch runtime.GOOS {
	case "linux":
		cmd := exec.Command("systemctl", "is-enabled", "citadel")
		return cmd.Run() == nil
	case "darwin":
		cmd := exec.Command("launchctl", "list", "ai.aceteam.citadel")
		return cmd.Run() == nil
	case "windows":
		cmd := exec.Command("sc", "query", "citadel")
		return cmd.Run() == nil
	}
	return false
}

// showNetworkingModal shows a combined panel for Expose Port, Port Forwards, and SSH Access.
func (cc *ControlCenter) showNetworkingModal() {
	cc.inModal = true

	// Left: menu list
	list := tview.NewList()
	list.SetBorder(true).SetTitle(" Networking ")
	list.SetHighlightFullLine(true)
	list.SetSelectedBackgroundColor(tcell.ColorDarkCyan)

	// Right: detail pane
	detailView := tview.NewTextView().
		SetDynamicColors(true).
		SetWordWrap(true)
	detailView.SetBorder(true).SetTitle(" Details ")

	type menuItem struct {
		name   string
		desc   string
		detail string
		action func()
	}

	// SSH status
	sshStatusStr := "[red]Not running[-]"
	sshDetail := "SSH server is not running on this machine."
	if isSSHServerRunning() {
		sshStatusStr = "[green]Running[-]"
		sshDetail = "SSH server is running on port 22."
	}
	if cc.data.Connected && cc.data.NodeIP != "" {
		sshDetail += fmt.Sprintf("\nRemote access: ssh user@%s", cc.data.NodeIP)
	}

	// Port forwards count
	fwdCount := len(cc.activeForwards)
	fwdStatus := "[gray]None active[-]"
	if fwdCount > 0 {
		fwdStatus = fmt.Sprintf("[green]%d active[-]", fwdCount)
	}

	items := []menuItem{
		{
			name:   "Expose Port",
			desc:   "Share a local port on the network",
			detail: "Creates a listener on the AceTeam VPN mesh that forwards\ntraffic to a local port on this machine.\n\nOther nodes on the network can connect to the exposed port\nvia your node's VPN IP address.",
			action: func() {
				cc.inModal = false
				cc.app.SetRoot(cc.rootView, true)
				cc.showExposePortModal()
			},
		},
		{
			name:   fmt.Sprintf("Port Forwards  %s", fwdStatus),
			desc:   "View and manage active tunnels",
			detail: fmt.Sprintf("Active port forwards: %d\n\nPort forwards expose local services to the AceTeam network.\nYou can close individual forwards from this panel.", fwdCount),
			action: func() {
				cc.inModal = false
				cc.app.SetRoot(cc.rootView, true)
				cc.showPortForwardsModal()
			},
		},
		{
			name:   fmt.Sprintf("SSH Access  %s", sshStatusStr),
			desc:   "SSH server status and setup",
			detail: fmt.Sprintf("%s\n\n%s", sshDetail, cc.sshSetupInstructions()),
			action: func() {
				cc.inModal = false
				cc.app.SetRoot(cc.rootView, true)
				cc.showSSHAccessModal()
			},
		},
	}

	// Update detail on selection change
	updateDetail := func(idx int) {
		if idx >= 0 && idx < len(items) {
			detailView.SetText(fmt.Sprintf(
				"[yellow::b]%s[-:-:-]\n[gray]%s[-]\n\n%s",
				items[idx].name, items[idx].desc, items[idx].detail,
			))
		}
	}
	updateDetail(0)

	for i, item := range items {
		idx := i
		itemCopy := item
		list.AddItem(item.name, item.desc, 0, func() {
			_ = idx
			itemCopy.action()
		})
	}

	list.SetChangedFunc(func(idx int, mainText, secondaryText string, shortcut rune) {
		updateDetail(idx)
	})

	list.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEsc {
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.updatePaneFocus()
			return nil
		}
		return event
	})

	layout := tview.NewFlex().
		AddItem(list, 0, 1, true).
		AddItem(detailView, 0, 1, false)

	cc.app.SetRoot(layout, true)
	cc.app.SetFocus(list)
}

// sshSetupInstructions returns OS-specific SSH setup instructions.
func (cc *ControlCenter) sshSetupInstructions() string {
	if isSSHServerRunning() {
		return "[green]SSH server is active and accepting connections.[-]"
	}
	switch runtime.GOOS {
	case "linux":
		return "To enable SSH:\n  sudo apt install openssh-server\n  sudo systemctl enable --now ssh"
	case "darwin":
		return "To enable SSH:\n  System Preferences > Sharing > Remote Login"
	case "windows":
		return "To enable SSH:\n  Settings > Apps > Optional Features > OpenSSH Server"
	default:
		return "Install and start an SSH server to enable remote access."
	}
}

// showNetworkModal shows connect or disconnect options based on current state (Action 0)
func (cc *ControlCenter) showNetworkModal() {
	if cc.data.Connected {
		cc.showDisconnectConfirmModal()
	} else {
		cc.showConnectModal()
	}
}

// showConnectModal checks for existing tailscale connection and shows appropriate options
func (cc *ControlCenter) showConnectModal() {
	// Check if already connected via system tailscale to same network
	if cc.data.SystemTailscaleRunning && cc.data.DualConnection {
		cc.showAlreadyConnectedModal()
		return
	}

	// Check if system tailscale is on the same headscale but citadel isn't connected yet
	running, ip, name, sameNetwork := DetectSystemTailscale(cc.nexusURL)
	if running && sameNetwork {
		cc.showTailscaleDetectedModal(ip, name)
		return
	}

	// Normal flow - start device auth
	cc.startDeviceAuthFlow()
}

// ShowLoginPrompt shows a modal prompting the user to log in if not connected.
// Returns true if the prompt was shown, false if already connected.
func (cc *ControlCenter) ShowLoginPrompt() bool {
	if cc.data.Connected {
		return false
	}

	cc.inModal = true

	modal := tview.NewModal().
		SetText(fmt.Sprintf(`[yellow::b]Not Connected[-:-:-]

You're not connected to the AceTeam Network.

Connect to enable:
%[1]s Remote access to your services
%[1]s Network-wide port forwarding
%[1]s Peer-to-peer connectivity
%[1]s Job queue processing

Log in now?`, Glyph(MarkerBullet))).
		AddButtons([]string{"Log In", "Continue Offline"}).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			cc.inModal = false
			if buttonLabel == "Log In" {
				cc.startDeviceAuthFlow()
			} else {
				cc.app.SetRoot(cc.rootView, true)
				cc.updatePaneFocus()
			}
		})

	cc.app.SetRoot(modal, true)
	cc.app.SetFocus(modal)
	return true
}

// QueueShowLoginPrompt safely queues the login prompt to be shown on the main thread.
// Use this when calling from a goroutine.
func (cc *ControlCenter) QueueShowLoginPrompt() {
	if cc.app == nil {
		return
	}
	cc.app.QueueUpdateDraw(func() {
		cc.ShowLoginPrompt()
	})
}

// showAlreadyConnectedModal explains dual connection status
func (cc *ControlCenter) showAlreadyConnectedModal() {
	var sb strings.Builder

	sb.WriteString("[green::b]Already Connected[-:-:-]\n\n")
	sb.WriteString("You have both connections active:\n\n")

	sb.WriteString("[yellow]System Tailscale:[-]\n")
	sb.WriteString(fmt.Sprintf("  %s (%s)\n", cc.data.SystemTailscaleName, cc.data.SystemTailscaleIP))
	sb.WriteString("  [gray]System-wide VPN, requires root[-]\n\n")

	sb.WriteString("[yellow]Citadel (embedded):[-]\n")
	sb.WriteString(fmt.Sprintf("  %s (%s)\n", cc.data.NodeName, cc.data.NodeIP))
	sb.WriteString("  [gray]App-specific, userspace networking[-]\n\n")

	sb.WriteString("[cyan]Both can coexist and reach each other on the mesh.[-]\n")
	sb.WriteString("[gray]Services exposed via Citadel use the Citadel IP.[-]\n")

	sb.WriteString("\n[gray]Press any key to close[-]")

	cc.showInfoModal("Network Status", sb.String())
}

// showTailscaleDetectedModal shows when system tailscale is already on the network
func (cc *ControlCenter) showTailscaleDetectedModal(tsIP, tsName string) {
	cc.inModal = true

	content := fmt.Sprintf(`[yellow::b]Tailscale Already Connected[-:-:-]

Your system Tailscale is already connected to the same network:

[yellow]System Tailscale:[-]
  %s (%s)

[cyan]Do you want to also connect via Citadel?[-]

[yellow]Differences:[-]
  [white]System Tailscale[-]
    %[3]s System-wide VPN (all apps use it)
    %[3]s Requires root/admin to install
    %[3]s Managed via 'tailscale' CLI

  [white]Citadel (embedded)[-]
    %[3]s App-specific (only Citadel services)
    %[3]s No root required (userspace networking)
    %[3]s Managed via this TUI
    %[3]s Separate identity on the mesh

[gray]Both can run simultaneously and reach each other.[-]`, tsName, tsIP, Glyph(MarkerBullet))

	modal := tview.NewModal().
		SetText(content).
		AddButtons([]string{"Cancel", "Connect Citadel Too"}).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			cc.inModal = false
			if buttonLabel == "Connect Citadel Too" {
				cc.startDeviceAuthFlow()
			} else {
				cc.app.SetRoot(cc.rootView, true)
				cc.updatePaneFocus()
			}
		})

	cc.app.SetRoot(modal, true)
	cc.app.SetFocus(modal)
}

// showDisconnectConfirmModal shows confirmation before disconnecting
func (cc *ControlCenter) showDisconnectConfirmModal() {
	cc.inModal = true

	nodeInfo := ""
	if cc.data.NodeName != "" {
		nodeInfo = fmt.Sprintf("\nNode: %s", cc.data.NodeName)
	}
	if cc.data.NodeIP != "" {
		nodeInfo += fmt.Sprintf("\nIP: %s", cc.data.NodeIP)
	}

	warningText := fmt.Sprintf(`[red::b]Disconnect from AceTeam Network?[-:-:-]
%[1]s

[yellow]Warning:[-]
%[2]s Your services will no longer be accessible
%[2]s Other nodes won't be able to connect to this machine
%[2]s Active port forwards will be closed

Are you sure you want to disconnect?`, nodeInfo, Glyph(MarkerBullet))

	modal := tview.NewModal().
		SetText(warningText).
		AddButtons([]string{"Cancel", "Disconnect"}).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			cc.inModal = false
			if buttonLabel == "Disconnect" {
				go cc.disconnectFromNetwork()
			}
			cc.app.SetRoot(cc.rootView, true)
			cc.app.SetFocus(cc.servicesView)
		})

	cc.app.SetRoot(modal, true)
	cc.app.SetFocus(modal)
}

// disconnectFromNetwork disconnects from the AceTeam network
func (cc *ControlCenter) disconnectFromNetwork() {
	cc.AddActivity("info", "Disconnecting from network...")

	if cc.deviceAuth.Disconnect == nil {
		cc.AddActivity("error", "Disconnect not available")
		return
	}

	if err := cc.deviceAuth.Disconnect(); err != nil {
		cc.AddActivity("error", fmt.Sprintf("Failed to disconnect: %v", err))
		return
	}

	// Close all active port forwards
	for _, fwd := range cc.activeForwards {
		if listener, ok := fwd.Listener.(net.Listener); ok {
			listener.Close()
		}
	}
	cc.activeForwards = nil

	cc.AddActivity("success", "Disconnected from network")
	cc.refresh()
}

// startDeviceAuthFlow starts the device authorization flow
func (cc *ControlCenter) startDeviceAuthFlow() {
	if cc.deviceAuth.StartFlow == nil {
		cc.AddActivity("error", "Device authorization not available")
		return
	}

	go func() {
		cc.AddActivity("info", "Starting device authorization...")

		// Start the flow to get device code
		authConfig, err := cc.deviceAuth.StartFlow()
		if err != nil {
			cc.AddActivity("error", fmt.Sprintf("Failed to start auth flow: %v", err))
			return
		}

		// Show the device auth modal
		cc.app.QueueUpdateDraw(func() {
			cc.showDeviceAuthModal(authConfig)
		})
	}()
}

// buildDeviceAuthContent renders the text body of the device-auth modal (the URL
// fallback, the manual-code box, the countdown/status line, and the hotkey row).
// It is a pure function of its inputs so it can be unit-tested; the QR code is
// rendered separately into its own TextView by showDeviceAuthModal.
func buildDeviceAuthContent(config *DeviceAuthConfig, completeURL, status string, expiresAt time.Time) string {
	codeLen := len(config.UserCode)
	boxWidth := codeLen + 6 // 3 spaces padding on each side
	topBottom := strings.Repeat("═", boxWidth)

	var sb strings.Builder
	sb.WriteString("\n[yellow::b]Device Authorization[-:-:-]\n\n")
	sb.WriteString("Scan the QR code above, or open this URL in your browser:\n\n")
	sb.WriteString(fmt.Sprintf("[white::b]%s[-:-:-]\n\n", completeURL))
	sb.WriteString("Or enter this code manually:\n\n")
	sb.WriteString(fmt.Sprintf("   [cyan::b]╔%s╗[-:-:-]\n", topBottom))
	sb.WriteString(fmt.Sprintf("   [cyan::b]║   %s   ║[-:-:-]\n", config.UserCode))
	sb.WriteString(fmt.Sprintf("   [cyan::b]╚%s╝[-:-:-]\n\n", topBottom))

	if status == "waiting" {
		remaining := time.Until(expiresAt)
		if remaining < 0 {
			remaining = 0
		}
		minutes := int(remaining.Minutes())
		seconds := int(remaining.Seconds()) % 60
		sb.WriteString(fmt.Sprintf("[gray]Waiting for authorization... (%d:%02d remaining)[-]\n", minutes, seconds))
	} else if status == "success" {
		sb.WriteString("[green::b]Authorization successful![-:-:-]\n")
	} else if strings.HasPrefix(status, "error:") {
		errMsg := strings.TrimPrefix(status, "error:")
		sb.WriteString(fmt.Sprintf("[red]%s[-]\n", errMsg))
	}

	// macOS firewall warning
	if runtime.GOOS == "darwin" {
		sb.WriteString("\n[gray]Note: macOS may ask to allow network access. Click 'Allow'.[-]\n")
	}

	sb.WriteString("\n[yellow]B[-] open browser  [yellow]C[-] copy link  [gray]Esc[-] cancel")
	return sb.String()
}

// showDeviceAuthModal displays the device authorization code and polls for completion
func (cc *ControlCenter) showDeviceAuthModal(config *DeviceAuthConfig) {
	config = snapshotDeviceAuthConfig(config)
	expiresAt, expiryErr := deviceAuthDeadline(config, time.Now())
	if expiryErr != nil {
		cc.AddActivity("error", "Device authorization is expired or has an invalid expiry")
		return
	}
	cc.inModal = true

	// Create a flex layout for the modal
	flex := tview.NewFlex().SetDirection(tview.FlexRow)

	// Content view
	contentView := tview.NewTextView().
		SetDynamicColors(true).
		SetTextAlign(tview.AlignCenter)

	// Build the complete verification URL. This is the exact enrollment payload
	// encoded in the QR code (verification_uri_complete + &v=1), so the QR, the
	// shown URL, and the B/copy-link actions all point to the identical target.
	// The web approval page ignores the extra v= param (see ui.BuildEnrollPayload).
	completeURL := ui.BuildEnrollPayload(config.VerificationURI, config.UserCode)

	// Render the scannable QR once (not per countdown tick). It reaches parity
	// with the CLI login flow so a phone can scan instead of typing the code.
	// Uses the plain full-block renderer (no ANSI) that displays correctly inside
	// a tview.TextView; see ui.RenderQRCodeBlocks and whatsapp_page.go for the
	// same proven pattern.
	qrStr := ui.RenderEnrollQRBlocks(config.VerificationURI, config.UserCode)
	if qrStr != "" {
		qrView := tview.NewTextView()
		qrView.SetDynamicColors(false) // block chars must not be parsed as color tags
		qrView.SetWrap(false)          // narrow terminals clip the QR rather than garbling it
		qrView.SetText(qrStr)
		qrView.SetBorder(true).SetTitle(" Scan to Connect ")
		// QR gets the flexible (proportional) top region; the URL + manual-code
		// fallback below is FIXED-height so it is ALWAYS visible, even on an
		// 80x24 SSH session where the full-block QR (~33 rows) cannot fit. If the
		// QR were the fixed item it would reserve all rows and push the fallback
		// (and the cancel hotkey) off-screen — the opposite of the requirement.
		flex.AddItem(qrView, 0, 1, false)
	}

	// Update function for countdown (touches only the content view; the QR is
	// rendered once above).
	updateContent := func(status string) {
		contentView.SetText(buildDeviceAuthContent(config, completeURL, status, expiresAt))
	}

	updateContent("waiting")
	contentView.SetBorder(true).SetTitle(" Connect to AceTeam Network ")
	contentView.SetScrollable(true) // never truncate the URL/code/hotkeys if body grows

	// Fixed height sized to the actual rendered body (+2 for the border) so the
	// fallback always fits and the QR takes the remaining space above it.
	bodyLines := len(strings.Split(buildDeviceAuthContent(config, completeURL, "waiting", expiresAt), "\n"))
	flex.AddItem(contentView, bodyLines+2, 0, true)

	// Initialize cancellation before installing callbacks or starting the poller.
	ctx, pollCancel := deviceAuthPollContext(cc.stopChan)

	// Input capture for escape, B, and C keys
	contentView.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEsc {
			pollCancel()
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.app.SetFocus(cc.servicesView)
			cc.AddActivity("info", "Authorization canceled")
			return nil
		}
		if event.Key() == tcell.KeyRune {
			switch event.Rune() {
			case 'b', 'B':
				// Open the bare verification page; the user code stays on
				// screen, never on the opener's command line.
				if err := platform.OpenURL(ui.BrowserVerificationURL(config.VerificationURI)); err != nil {
					cc.AddActivity("warning", fmt.Sprintf("Failed to open browser: %v", err))
				} else {
					cc.AddActivity("info", "Opened browser")
				}
				return nil
			case 'c', 'C':
				// Copy URL to clipboard
				if err := platform.CopyToClipboard(completeURL); err != nil {
					cc.AddActivity("warning", fmt.Sprintf("Failed to copy: %v", err))
				} else {
					cc.AddActivity("success", "Link copied to clipboard")
				}
				return nil
			}
		}
		return event
	})

	cc.app.SetRoot(flex, true)
	cc.app.SetFocus(contentView)

	// Start polling in background
	go func() {
		defer pollCancel()

		// Start countdown ticker
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		wait := func(ctx context.Context, delay time.Duration) error {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-timer.C:
					return nil
				case <-ticker.C:
					if err := deviceAuthPollValid(ctx, time.Now(), expiresAt); err != nil {
						return err
					}
					cc.app.QueueUpdateDraw(func() {
						if cc.inModal {
							updateContent("waiting")
						}
					})
				}
			}
		}
		token, err := pollDeviceAuthorizationWithCleanup(ctx, config, expiresAt, cc.deviceAuth, wait, time.Now)
		if err == nil {
			err = deviceAuthPollValid(ctx, time.Now(), expiresAt)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			if errors.Is(err, errDeviceAuthExpired) {
				cc.app.QueueUpdateDraw(func() {
					cc.inModal = false
					cc.app.SetRoot(cc.rootView, true)
					cc.app.SetFocus(cc.servicesView)
				})
				cc.AddActivity("error", "Device authorization expired")
				return
			}
			cc.app.QueueUpdateDraw(func() { updateContent("error:" + err.Error()) })
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			cc.app.QueueUpdateDraw(func() {
				cc.inModal = false
				cc.app.SetRoot(cc.rootView, true)
				cc.app.SetFocus(cc.servicesView)
			})
			cc.AddActivity("error", fmt.Sprintf("Authorization failed: %v", err))
			return
		}
		cc.AddActivity("info", "Connecting to network...")
		if runtime.GOOS == "darwin" {
			cc.AddActivity("info", "macOS may prompt for network access - click 'Allow'")
		}
		// Registration and linking still gate all success and worker startup.
		connect := func(key, code string) error {
			if token == nil || token.Authkey != key {
				return errors.New("current device authorization is missing")
			}
			return connectCurrentDeviceAuthorization(ctx, expiresAt, time.Now, deviceAuthCallbacksFor(config, cc.deviceAuth).Connect, token, code)
		}
		if err := completeDeviceEnrollment(token.Authkey, config.DeviceCode, connect, func() {
			cc.app.QueueUpdateDraw(func() { updateContent("success") })
			cc.AddActivity("success", "Connected to AceTeam Network")
			cc.refresh()
			if cc.onConnect != nil {
				cc.onConnect(cc.AddActivity)
			}
			cc.ShowChat()
			cc.deviceURL = cc.authServiceURL + "/fabric"
			cc.AddActivity("info", fmt.Sprintf("View your device: %s", cc.deviceURL))
			cc.AddActivity("info", "Press [V] to open in browser")
		}); err != nil {
			cc.AddActivity("error", fmt.Sprintf("Enrollment incomplete: %v", err))
		}
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		cc.app.QueueUpdateDraw(func() {
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.app.SetFocus(cc.servicesView)
		})
	}()
}

// completeDeviceEnrollment gates every successful-enrollment action on a
// completed network registration and device link, including worker startup.
func completeDeviceEnrollment(authkey, deviceCode string, connect func(string, string) error, onLinked func()) error {
	if authkey == "" || deviceCode == "" {
		return fmt.Errorf("current device authorization is missing")
	}
	if connect == nil {
		return fmt.Errorf("device enrollment connection is unavailable")
	}
	if err := connect(authkey, deviceCode); err != nil {
		return err
	}
	if onLinked != nil {
		onLinked()
	}
	return nil
}

// showNodeDetailModal shows detailed node information
func (cc *ControlCenter) showNodeDetailModal() {
	var sb strings.Builder

	sb.WriteString("[yellow::b]Node Information[-:-:-]\n\n")

	nodeName := cc.data.NodeName
	if nodeName == "" {
		nodeName = "unknown"
	}

	sb.WriteString(fmt.Sprintf("[yellow]Name:[-]    %s\n", nodeName))
	if cc.data.OrgID != "" {
		orgDisplay := cc.data.OrgID
		if cc.data.OrgName != "" {
			orgDisplay = cc.data.OrgName
		} else if len(cc.data.OrgID) > 12 {
			orgDisplay = cc.data.OrgID[:12] + "..."
		}
		sb.WriteString(fmt.Sprintf("[yellow]Org:[-]     %s\n", orgDisplay))
	}
	if cc.data.UserEmail != "" {
		sb.WriteString(fmt.Sprintf("[yellow]User:[-]    %s\n", cc.data.UserEmail))
		if cc.data.UserName != "" && cc.data.UserName != cc.data.UserEmail {
			sb.WriteString(fmt.Sprintf("[yellow]Name:[-]    %s\n", cc.data.UserName))
		}
	}
	sb.WriteString(fmt.Sprintf("[yellow]Version:[-] %s\n", cc.data.Version))

	// Network status and IPs
	sb.WriteString("\n[yellow::b]Network[-:-:-]\n")

	if cc.data.DualConnection {
		// Both connections active
		sb.WriteString(fmt.Sprintf("[green]%s Dual Connection Active[-]\n\n", Glyph(MarkerActive)))

		sb.WriteString("[cyan]Citadel (embedded tsnet):[-]\n")
		sb.WriteString(fmt.Sprintf("  IP: [white]%s[-]\n", cc.data.NodeIP))
		sb.WriteString(fmt.Sprintf("  [gray]%s App-specific networking (only Citadel)[-]\n", Glyph(MarkerBullet)))
		sb.WriteString(fmt.Sprintf("  [gray]%s No root required (userspace)[-]\n", Glyph(MarkerBullet)))
		sb.WriteString(fmt.Sprintf("  [gray]%s Services exposed via this IP[-]\n\n", Glyph(MarkerBullet)))

		sb.WriteString("[blue]System Tailscale:[-]\n")
		if cc.data.SystemTailscaleName != "" {
			sb.WriteString(fmt.Sprintf("  Name: %s\n", cc.data.SystemTailscaleName))
		}
		sb.WriteString(fmt.Sprintf("  IP: [white]%s[-]\n", cc.data.SystemTailscaleIP))
		sb.WriteString(fmt.Sprintf("  [gray]%s System-wide VPN (all apps)[-]\n", Glyph(MarkerBullet)))
		sb.WriteString(fmt.Sprintf("  [gray]%s Managed via 'tailscale' CLI[-]\n\n", Glyph(MarkerBullet)))

		sb.WriteString("[gray]Both can coexist and reach each other on the mesh.[-]\n")

	} else if cc.data.Connected {
		sb.WriteString(fmt.Sprintf("[green]%s Connected via Citadel[-]\n", Glyph(MarkerActive)))
		sb.WriteString(fmt.Sprintf("  IP: [white]%s[-]\n", cc.data.NodeIP))
		sb.WriteString("  [gray]Embedded tsnet - app-specific, no root needed[-]\n")

		if cc.data.SystemTailscaleRunning {
			sb.WriteString(fmt.Sprintf("\n[gray]System Tailscale also running: %s (%s)[-]\n",
				cc.data.SystemTailscaleName, cc.data.SystemTailscaleIP))
		}

	} else if cc.data.SystemTailscaleRunning {
		sb.WriteString(fmt.Sprintf("[blue]%s Connected via System Tailscale[-]\n", Glyph(MarkerActive)))
		if cc.data.SystemTailscaleName != "" {
			sb.WriteString(fmt.Sprintf("  Name: %s\n", cc.data.SystemTailscaleName))
		}
		sb.WriteString(fmt.Sprintf("  IP: [white]%s[-]\n", cc.data.SystemTailscaleIP))
		sb.WriteString("\n[gray]Press 0 to also connect via Citadel[-]\n")

	} else {
		sb.WriteString(fmt.Sprintf("[gray]%s Not connected[-]\n", Glyph(MarkerInactive)))
		sb.WriteString("[gray]Press 0 to connect to network[-]\n")
	}

	if cc.sharing.Load == nil {
		sb.WriteString("\n[gray]Press any key to close[-]")
		cc.showInfoModal("Node Details", sb.String())
		return
	}

	// Sharing is loaded only when this view opens. It is not part of the
	// periodic status refresh, so idle TUI runs do not poll the route.
	render := func(info *SharingInfo, err error, loading bool) string {
		controls := ""
		if !loading {
			controls = "\n[white::b]a[-:-:-] Add organization   [white::b]x[-:-:-] Remove organization\n"
		}
		return sb.String() + renderSharingSection(info, err, loading) + controls + "\n[gray]Press any key to close[-]"
	}
	view := cc.showInfoModalView("Node Details", render(nil, nil, true))
	view.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Rune() {
		case 'a':
			cc.showSharingAddModal()
			return nil
		case 'x':
			cc.showSharingRemoveModal()
			return nil
		}
		cc.inModal = false
		cc.app.SetRoot(cc.rootView, true)
		cc.app.SetFocus(cc.servicesView)
		return nil
	})
	cc.loadSharingInto(view, render)
}

// showSystemDetailModal shows detailed system information
func (cc *ControlCenter) showSystemDetailModal() {
	var sb strings.Builder

	sb.WriteString("[yellow::b]System Information[-:-:-]\n\n")

	// CPU
	sb.WriteString("[yellow]CPU[-]\n")
	sb.WriteString(fmt.Sprintf("  Usage: %.1f%%\n", cc.data.CPUPercent))

	// Memory
	sb.WriteString("\n[yellow]Memory[-]\n")
	sb.WriteString(fmt.Sprintf("  Usage: %.1f%%\n", cc.data.MemoryPercent))
	sb.WriteString(fmt.Sprintf("  Used:  %s / %s\n", cc.data.MemoryUsed, cc.data.MemoryTotal))

	// Disk
	sb.WriteString("\n[yellow]Disk[-]\n")
	sb.WriteString(fmt.Sprintf("  Usage: %.1f%%\n", cc.data.DiskPercent))
	sb.WriteString(fmt.Sprintf("  Used:  %s / %s\n", cc.data.DiskUsed, cc.data.DiskTotal))

	// GPU
	if cc.data.GPUName != "" {
		sb.WriteString("\n[yellow]GPU[-]\n")
		sb.WriteString(fmt.Sprintf("  Model:       %s\n", cc.data.GPUName))
		sb.WriteString(fmt.Sprintf("  Utilization: %.1f%%\n", cc.data.GPUUtilization))
		sb.WriteString(fmt.Sprintf("  Memory:      %s\n", cc.data.GPUMemory))
		sb.WriteString(fmt.Sprintf("  Temperature: %s\n", cc.data.GPUTemp))
	} else {
		sb.WriteString("\n[gray]No GPU detected[-]\n")
	}

	// OS info
	sb.WriteString(fmt.Sprintf("\n[yellow]Platform:[-] %s/%s\n", runtime.GOOS, runtime.GOARCH))

	sb.WriteString("\n[gray]Press any key to close[-]")

	cc.showInfoModal("System Details", sb.String())
}

// showJobsDetailModal shows detailed jobs/worker information with controls
func (cc *ControlCenter) showJobsDetailModal() {
	cc.inModal = true

	// Create a fullscreen view
	textView := tview.NewTextView().
		SetDynamicColors(true).
		SetScrollable(true)

	// Update function to rebuild content
	updateContent := func() {
		if cc.data.SharedWorker {
			cc.sharedWorkerDetailView = textView
			textView.SetText(renderSharedWorkerStatus(cc.data, time.Now()) + "\n[gray]Esc: close this monitor view[-]")
			return
		}
		var sb strings.Builder

		sb.WriteString("[yellow::b]Worker & Queue Information[-:-:-]\n\n")

		// Worker status
		sb.WriteString("[yellow]Worker Status[-]\n")
		if cc.data.WorkerRunning {
			sb.WriteString(fmt.Sprintf("  [green]%s Active[-]\n", Glyph(MarkerActive)))
		} else {
			sb.WriteString(fmt.Sprintf("  [gray]%s Stopped[-]\n", Glyph(MarkerInactive)))
		}

		// Queue subscriptions
		sb.WriteString("\n[yellow]Queue Subscriptions[-]\n")
		if len(cc.data.Queues) > 0 {
			for _, q := range cc.data.Queues {
				statusIcon := "[gray]" + Glyph(MarkerInactive) + "[-]"
				if q.Connected {
					statusIcon = "[green]" + Glyph(MarkerActive) + "[-]"
				}
				sb.WriteString(fmt.Sprintf("  %s %s [gray](%s)[-]", statusIcon, q.Name, q.Type))
				if q.PendingCount > 0 {
					sb.WriteString(fmt.Sprintf(" [yellow]%d pending[-]", q.PendingCount))
				}
				sb.WriteString("\n")
			}
		} else if cc.data.WorkerQueue != "" {
			sb.WriteString(fmt.Sprintf("  [green]%s[-] %s\n", Glyph(MarkerActive), cc.data.WorkerQueue))
		} else if cc.data.WorkerRunning {
			sb.WriteString(fmt.Sprintf("  [green]%s[-] default queue\n", Glyph(MarkerActive)))
		} else {
			sb.WriteString("  [gray]not subscribed[-]\n")
		}

		// Job stats
		sb.WriteString("\n[yellow]Job Statistics[-]\n")
		sb.WriteString(fmt.Sprintf("  Pending:    %d\n", cc.data.Jobs.Pending))
		sb.WriteString(fmt.Sprintf("  Processing: %d\n", cc.data.Jobs.Processing))
		sb.WriteString(fmt.Sprintf("  Completed:  %d\n", cc.data.Jobs.Completed))
		if cc.data.Jobs.Failed > 0 {
			sb.WriteString(fmt.Sprintf("  Failed:     [red]%d[-]\n", cc.data.Jobs.Failed))
		}

		// Recent jobs - show all with full details
		recentJobs := cc.GetRecentJobs()
		if len(recentJobs) > 0 {
			sb.WriteString("\n[yellow]Recent Jobs (last 10)[-]\n")
			sb.WriteString("  [gray]TYPE              STATUS    DURATION   TIME[-]\n")
			for _, job := range recentJobs {
				// Marker width is padded to 2 runes in ASCII mode ("OK" is the
				// widest fallback) so success/failed/running rows stay aligned;
				// every emoji glyph is 1 rune, so PadGlyph is a no-op there and
				// this matches the original hand-tuned emoji-mode spacing.
				statusIcon := "[green]" + PadGlyph(MarkerOK, 2) + " success[-]"
				if job.Status == "failed" {
					statusIcon = "[red]" + PadGlyph(MarkerError, 2) + " failed [-]"
				} else if job.Status == "processing" {
					statusIcon = "[cyan]" + PadGlyph(MarkerActive, 2) + " running[-]"
				}

				timeStr := job.StartedAt.Format("15:04:05")
				durationStr := "-"
				if job.Duration > 0 {
					if job.Duration < time.Second {
						durationStr = fmt.Sprintf("%dms", job.Duration.Milliseconds())
					} else {
						durationStr = fmt.Sprintf("%.2fs", job.Duration.Seconds())
					}
				}

				jobType := job.Type
				if len(jobType) > 16 {
					jobType = jobType[:13] + "..."
				}

				sb.WriteString(fmt.Sprintf("  %-16s  %s  %8s   %s\n",
					jobType, statusIcon, durationStr, timeStr))

				if job.Error != "" {
					errMsg := job.Error
					if len(errMsg) > 50 {
						errMsg = errMsg[:47] + "..."
					}
					sb.WriteString(fmt.Sprintf("    [red]Error: %s[-]\n", errMsg))
				}
			}
		} else {
			sb.WriteString("\n[gray]No jobs processed yet[-]\n")
		}

		// Controls help
		sb.WriteString("\n[gray]─────────────────────────────────────────[-]\n")
		if cc.data.WorkerRunning {
			sb.WriteString("[yellow]s[-] Stop Worker  │  [yellow]Esc[-] Close")
		} else {
			sb.WriteString("[yellow]s[-] Start Worker  │  [yellow]Esc[-] Close")
		}

		textView.SetText(sb.String())
	}

	updateContent()
	textView.SetBorder(true).SetTitle(" Jobs (Full Screen) ")

	textView.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Key() {
		case tcell.KeyEsc:
			cc.inModal = false
			cc.sharedWorkerDetailView = nil
			cc.app.SetRoot(cc.rootView, true)
			cc.updatePaneFocus()
			return nil
		case tcell.KeyRune:
			switch event.Rune() {
			case 's', 'S':
				if cc.data.SharedWorker {
					return nil
				}
				if cc.data.WorkerRunning {
					cc.stopWorker()
				} else {
					cc.startWorker()
				}
				// Refresh view after a short delay
				go func() {
					time.Sleep(500 * time.Millisecond)
					cc.app.QueueUpdateDraw(func() {
						updateContent()
					})
				}()
				return nil
			}
		}
		return event
	})

	cc.app.SetRoot(textView, true)
	cc.app.SetFocus(textView)
}

// startWorker starts the worker via callbacks
func (cc *ControlCenter) startWorker() {
	if cc.worker.Start == nil {
		cc.AddActivity("error", "Worker management not available")
		return
	}

	if cc.worker.IsRunning != nil && cc.worker.IsRunning() {
		cc.AddActivity("info", "Worker is already running")
		return
	}

	go func() {
		cc.AddActivity("info", "Starting worker...")

		// Pass activity callback so worker can log to the TUI
		err := cc.worker.Start(cc.AddActivity)
		if err != nil {
			cc.AddActivity("error", fmt.Sprintf("Failed to start worker: %v", err))
			return
		}

		cc.data.WorkerRunning = true
		cc.AddActivity("success", "Worker started")

		// Update the jobs panel
		cc.app.QueueUpdateDraw(func() {
			cc.updateJobsPanel()
		})
	}()
}

// stopWorker stops the worker via callbacks
func (cc *ControlCenter) stopWorker() {
	if cc.worker.Stop == nil {
		cc.AddActivity("error", "Worker management not available")
		return
	}

	if cc.worker.IsRunning != nil && !cc.worker.IsRunning() {
		cc.AddActivity("info", "Worker is not running")
		return
	}

	go func() {
		cc.AddActivity("info", "Stopping worker...")

		err := cc.worker.Stop()
		if err != nil {
			cc.AddActivity("error", fmt.Sprintf("Failed to stop worker: %v", err))
			return
		}

		cc.data.WorkerRunning = false
		cc.AddActivity("success", "Worker stopped")

		// Update the jobs panel
		cc.app.QueueUpdateDraw(func() {
			cc.updateJobsPanel()
		})
	}()
}

// peerModalKeyHandler builds the input-capture callback for the Network Peers
// modal table. Extracted from showPeerDetailModal (issue #761) so the
// Enter=connect / p=ping / Esc=close routing is a plain function of a key
// event and three callbacks, independent of tview widget state, live mesh
// connectivity, or a running event loop: a test can supply fake
// connect/ping/close callbacks and assert which one a given key fires,
// without a live tview screen or mesh.
func (cc *ControlCenter) peerModalKeyHandler(connectSelected, pingSelected, closeModal func()) func(event *tcell.EventKey) *tcell.EventKey {
	return func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Key() {
		case tcell.KeyEsc:
			closeModal()
			return nil
		case tcell.KeyEnter:
			connectSelected()
			return nil
		case tcell.KeyRune:
			if event.Rune() == 'p' || event.Rune() == 'P' {
				pingSelected()
				return nil
			}
		}
		return event
	}
}

// showPeerDetailModal shows a modal with peer details, connect, and ping options.
func (cc *ControlCenter) showPeerDetailModal() {
	if !cc.data.Connected || len(cc.data.Peers) == 0 {
		cc.AddActivity("info", "No peers available")
		return
	}

	row, _ := cc.peersView.GetSelection()
	if row < 1 || row > len(cc.data.Peers) {
		return
	}

	cc.inModal = true

	// Create a table for peer list with ping capability
	table := tview.NewTable().
		SetBorders(false).
		SetSelectable(true, false).
		SetFixed(1, 0)
	table.SetBorder(true).SetTitle(" Network Peers (Enter=connect, p=ping, Esc=close) ")

	// Header
	headers := []string{" ", "HOSTNAME", "IP", "STATUS", "LATENCY"}
	for i, h := range headers {
		cell := tview.NewTableCell("[yellow::b]" + h + "[-:-:-]").SetSelectable(false)
		table.SetCell(0, i, cell)
	}

	// Populate peers
	for i, p := range cc.data.Peers {
		tableRow := i + 1
		icon := "[gray]" + Glyph(MarkerInactive) + "[-]"
		statusText := "[gray]offline[-]"
		if p.Online {
			icon = "[green]" + Glyph(MarkerActive) + "[-]"
			statusText = "[green]online[-]"
		}

		table.SetCell(tableRow, 0, tview.NewTableCell(icon).SetSelectable(true))
		table.SetCell(tableRow, 1, tview.NewTableCell(p.Hostname).SetSelectable(true))
		table.SetCell(tableRow, 2, tview.NewTableCell("[gray]"+p.IP+"[-]").SetSelectable(true))
		table.SetCell(tableRow, 3, tview.NewTableCell(statusText).SetSelectable(true))

		latency := p.Latency
		if latency == "" {
			latency = "-"
		}
		table.SetCell(tableRow, 4, tview.NewTableCell("[gray]"+latency+"[-]").SetSelectable(true))
	}

	// Select the peer we came from
	table.Select(row, 0)

	// Ping function
	pingSelected := func() {
		selectedRow, _ := table.GetSelection()
		if selectedRow < 1 || selectedRow > len(cc.data.Peers) {
			return
		}
		selectedPeer := cc.data.Peers[selectedRow-1]
		if selectedPeer.IP == "" {
			cc.AddActivity("warning", fmt.Sprintf("No IP for %s", selectedPeer.Hostname))
			return
		}

		// Update table to show pinging
		table.SetCell(selectedRow, 4, tview.NewTableCell("[yellow]pinging...[-]").SetSelectable(true))

		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			latency, connType, relay, err := network.PingPeer(ctx, selectedPeer.IP)

			cc.app.QueueUpdateDraw(func() {
				if err != nil {
					table.SetCell(selectedRow, 4, tview.NewTableCell("[red]unreachable[-]").SetSelectable(true))
					cc.AddActivity("warning", fmt.Sprintf("%s: unreachable", selectedPeer.Hostname))
				} else {
					connInfo := connType
					if relay != "" {
						connInfo = fmt.Sprintf("relay:%s", relay)
					}
					latencyStr := fmt.Sprintf("%.1fms (%s)", latency, connInfo)
					table.SetCell(selectedRow, 4, tview.NewTableCell("[green]"+latencyStr+"[-]").SetSelectable(true))
					cc.AddActivity("success", fmt.Sprintf("%s: %.1fms (%s)", selectedPeer.Hostname, latency, connInfo))
				}
			})
		}()
	}

	// Connect function: opens an interactive shell on the selected peer
	// (issue #761). Enter used to be bound to ping, which was redundant with
	// 'p'; the natural action on a selected peer is to connect to it.
	//
	// Reuses the same connect path as `citadel connect <peer>` (#754/PR #756)
	// via cc.connectToPeerFn: ts-net terminal endpoint first, node-passcode
	// prompt on the gate, raw-sshd fallback only when unreachable. That path
	// takes over stdin/stdout directly (raw terminal mode, blocking read/write
	// loop) to drive the remote shell, which would otherwise fight tview's own
	// terminal-mode screen for the same TTY. cc.app.Suspend() is tview's
	// documented mechanism for exactly this: it exits terminal UI mode
	// (restoring the TTY to normal/cooked mode), runs the given function
	// synchronously, and re-enters terminal UI mode (redrawing the TUI) only
	// after that function returns, so the connect session gets the terminal
	// to itself and the Control Center is guaranteed to be restored afterward,
	// including on error or a non-zero remote exit.
	connectSelected := func() {
		selectedRow, _ := table.GetSelection()
		if selectedRow < 1 || selectedRow > len(cc.data.Peers) {
			return
		}
		selectedPeer := cc.data.Peers[selectedRow-1]
		if selectedPeer.IP == "" {
			cc.AddActivity("warning", fmt.Sprintf("No IP for %s", selectedPeer.Hostname))
			return
		}
		if cc.connectToPeerFn == nil {
			cc.AddActivity("warning", "Connect is not available")
			return
		}

		var connectErr error
		suspended := cc.app.Suspend(func() {
			connectErr = cc.connectToPeerFn(selectedPeer.IP)
		})
		if !suspended {
			// Suspend() returns false without calling the given function when
			// the screen is already gone (e.g. the Control Center is mid-exit).
			// Report this explicitly rather than falling through to the
			// success message below with connectErr still nil, which would be
			// a silent no-op reported as a normal disconnect.
			cc.AddActivity("error", fmt.Sprintf("Could not suspend the TUI to connect to %s", selectedPeer.Hostname))
			return
		}
		if connectErr != nil {
			// Surfaced whether the terminal endpoint was unreachable, the
			// passcode was rejected, or anything else connectToNode returns:
			// never a silent no-op.
			cc.AddActivity("error", fmt.Sprintf("Connect to %s failed: %v", selectedPeer.Hostname, connectErr))
		} else {
			cc.AddActivity("info", fmt.Sprintf("Disconnected from %s", selectedPeer.Hostname))
		}
	}

	closeModal := func() {
		cc.inModal = false
		cc.app.SetRoot(cc.rootView, true)
		cc.updatePaneFocus()
	}

	table.SetInputCapture(cc.peerModalKeyHandler(connectSelected, pingSelected, closeModal))

	cc.app.SetRoot(table, true)
	cc.app.SetFocus(table)
}

// builtinServiceDef defines a built-in service with its permission toggle and detail info.
type builtinServiceDef struct {
	name    string
	desc    string
	detail  string
	enabled *bool
	// readOnly rows describe saved metadata, not an enabled execution surface.
	readOnly bool
}

// saveBuiltinPermissions persists a modal toggle and immediately rebuilds the
// always-visible Actions panel from the saved state. Keeping the refresh in the
// save seam prevents a successful write from leaving the N/5 summary stale.
func (cc *ControlCenter) saveBuiltinPermissions(perms *config.Permissions, name string, enabled bool) error {
	save := func() error { return cc.permissions.Save(perms) }
	if cc.permissions.SaveToggle != nil {
		save = func() error { return cc.permissions.SaveToggle(name, enabled) }
	}
	if err := save(); err != nil {
		return err
	}

	state := "enabled"
	if !enabled {
		state = "disabled"
	}
	cc.updateActionsPanel()

	if apply := cc.permissions.Apply; apply != nil {
		run := cc.applyAsync
		if run == nil {
			run = func(fn func()) { go fn() }
		}
		// Starting a listener can block (token cache fetch, display probe),
		// so it never runs on the UI goroutine.
		run(func() {
			applyState, err := apply(name, enabled)
			if err != nil {
				cc.AddActivity("warning", fmt.Sprintf("%s %s (saved, not applied: %v; restart Control Center to apply)", name, state, err))
				return
			}
			cc.AddActivity("info", fmt.Sprintf("%s %s (%s)", name, state, applyState))
		})
		return nil
	}

	applyState := "restart pending"
	if name == "Shell" {
		applyState = "applied live"
	}
	cc.AddActivity("info", fmt.Sprintf("%s %s (%s)", name, state, applyState))
	return nil
}

// showBuiltinServicesModal displays the unified Built-in Services panel.
// Combines the old permissions modal with per-service status and details.
// Available services can be toggled; saved-only rows are read-only. A detail
// pane updates as you navigate.
func (cc *ControlCenter) showBuiltinServicesModal() {
	if cc.permissions.Load == nil || cc.permissions.Save == nil {
		cc.AddActivity("warning", "Permissions not configured")
		return
	}

	cc.inModal = true

	perms := cc.permissions.Load()

	// SSH status for detail
	sshStatus := "Not running"
	if isSSHServerRunning() {
		sshStatus = "Running on port 22"
	}

	// Build service definitions with details
	services := []builtinServiceDef{
		{
			name:    "Console",
			desc:    "Remote terminal access (default OFF)",
			detail:  "Provides WebSocket-based terminal access to this machine.\nRemote users can open a shell session through the AceTeam web UI.\n\n[red]Default OFF (opt-in) + passcode-gated:[-] a fresh node\ndoes not expose a terminal. When enabled it still requires the node\npasscode, so enabling is not the same as opening it to the org mesh.\nGateway route: /terminal",
			enabled: &perms.Console,
		},
		{
			name:    "Browser",
			desc:    "Isolated co-browse sessions (default OFF)",
			detail:  "Allows agents to use an isolated browser session. Requires the node passcode outside the co-browse-only setup posture. Does not grant real-screen access.",
			enabled: &perms.Browser,
		},
		{
			name:    "Desktop",
			desc:    "VNC, screenshots, remote actions (default OFF)",
			detail:  "Enables remote desktop access via VNC and screenshot capture.\nIncludes remote keyboard/mouse actions.\n\n[red]Default OFF (opt-in) + passcode-gated:[-] a fresh node\ndoes not expose its screen. When enabled it still requires the node\npasscode.\nGateway routes: /vnc, /api/screenshot, /api/actions",
			enabled: &perms.Desktop,
		},
		{
			name:    "Files",
			desc:    "File browser API (default OFF)",
			detail:  "Exposes a file browser API for remote file access.\nAllows reading, writing, and searching files on this machine.\n\n[red]Default OFF (opt-in) + passcode-gated:[-] a fresh node\ndoes not expose its filesystem. When enabled it still requires the\nnode passcode.\nGateway routes: /api/files/*",
			enabled: &perms.Files,
		},
		{
			name:    "Services",
			desc:    "Service list and management",
			detail:  "Allows remote users to view and manage Docker services.\nIncludes start, stop, restart, and log access.\nGateway route: /services",
			enabled: &perms.Services,
		},
		{
			name:    "SSH",
			desc:    "SSH authorized_keys sync",
			detail:  fmt.Sprintf("Syncs SSH authorized keys from the AceTeam platform.\nLocal SSH server: %s\nGateway route: /ssh", sshStatus),
			enabled: &perms.SSH,
		},
		{
			name:    "Shell",
			desc:    "Remote shell command execution",
			detail:  "Allows dispatched SHELL_COMMAND jobs to run through /bin/sh on this node.\nGoverns the platform node-management tabs (logs/services/docker).\nDisable to make the node refuse all remote shell execution.\n\n[red]Default OFF (opt-in) + passcode-gated:[-] a fresh node\nrefuses shell. When enabled it still requires the node passcode\npresented per command, so enabling alone does not open it.\nInherited secrets are always scrubbed from the command environment.",
			enabled: &perms.Shell,
		},
		{
			name:     "Harness",
			desc:     "Saved local setting; execution not wired",
			detail:   "Read-only saved setting for the future typed harness driver.\nNo harness job or vendor process is enabled by this setting.\n\nUse citadel permission harness enable or\ncitadel permission harness disable at the local CLI to change it.\nIt is independent of Shell, Console, Files and other permissions.\nIdentity, profile and native isolation checks remain outstanding.",
			enabled:  &perms.Harness,
			readOnly: true,
		},
	}

	// Left: service list table
	table := tview.NewTable().
		SetBorders(false).
		SetSelectable(true, false)
	table.SetBorder(true).SetTitle(" Built-in Services ")
	table.SetSelectedStyle(tcell.StyleDefault.
		Background(tcell.ColorDarkBlue).
		Foreground(tcell.ColorWhite))

	// Right: detail pane
	detailView := tview.NewTextView().
		SetDynamicColors(true).
		SetWordWrap(true)
	detailView.SetBorder(true).SetTitle(" Details ")

	renderRows := func() {
		table.Clear()
		for i, svc := range services {
			checkbox := Glyph(MarkerError)
			stateColor := "[red]"
			statusText := "disabled"
			if *svc.enabled {
				checkbox = Glyph(MarkerOK)
				stateColor = "[green]"
				statusText = "enabled"
			}
			if svc.readOnly {
				checkbox = "-"
				stateColor = "[gray]"
				statusText = "saved " + statusText
			}
			table.SetCell(i, 0, tview.NewTableCell(fmt.Sprintf(" %s%s[-]", stateColor, checkbox)).SetSelectable(true))
			table.SetCell(i, 1, tview.NewTableCell(fmt.Sprintf(" [white::b]%s[-:-:-]", svc.name)).SetSelectable(true).SetExpansion(1))
			table.SetCell(i, 2, tview.NewTableCell(fmt.Sprintf(" %s%s[-]", stateColor, statusText)).SetSelectable(true))
		}
	}
	renderRows()
	table.Select(0, 0)

	// passcodeStatusLine renders the current node-passcode state (citadel#760).
	// It calls Load() fresh on every render instead of reusing the outer
	// perms snapshot, so re-opening this modal after a set/rotate/clear (which
	// tears down and rebuilds it) always shows the current on-disk state.
	passcodeStatusLine := func() string {
		status := "[red]NOT SET[-]"
		if cc.permissions.Load != nil && cc.permissions.Load().HasPasscode() {
			status = "[green]SET[-]"
		}
		return fmt.Sprintf("[yellow::b]Node Passcode:[-:-:-] %s   [gray](gates Console/Desktop/Files/Shell, press[-] [yellow::b]P[-:-:-] [gray]to manage)[-]", status)
	}

	updateDetail := func(row int) {
		if row < 0 || row >= len(services) {
			return
		}
		svc := services[row]
		statusLine := "[red]DISABLED[-]"
		if *svc.enabled {
			statusLine = "[green]ENABLED[-]"
		}
		toggleHint := "[gray]Space/Enter[-] toggle"
		if svc.readOnly {
			statusLine = "[gray]SAVED DISABLED[-]"
			if *svc.enabled {
				statusLine = "[gray]SAVED ENABLED[-]"
			}
			toggleHint = "[gray]Read-only saved setting[-]"
		}
		detailView.SetText(fmt.Sprintf(
			"[yellow::b]%s[-:-:-]  %s\n\n[gray]%s[-]\n\n%s\n\n%s\n\n%s  [gray]+[-] add Docker service  [gray]P[-] passcode  [gray]Esc[-] close",
			svc.name, statusLine, svc.desc, svc.detail, passcodeStatusLine(), toggleHint,
		))
	}
	updateDetail(0)

	table.SetSelectionChangedFunc(func(row, col int) {
		updateDetail(row)
	})

	toggle := func(row int) {
		if row < 0 || row >= len(services) {
			return
		}
		if services[row].readOnly {
			cc.AddActivity("info", "Harness setting is read-only here; use citadel permission harness at the local CLI. Execution is not wired.")
			return
		}
		*services[row].enabled = !*services[row].enabled
		renderRows()
		table.Select(row, 0)
		updateDetail(row)

		if err := cc.saveBuiltinPermissions(perms, services[row].name, *services[row].enabled); err != nil {
			cc.AddActivity("error", fmt.Sprintf("Failed to save permissions: %v", err))
		} else {
			// Passcode reminder (aceteam#6524): a sensitive surface
			// (Console/Desktop/Files/Shell) that is enabled without a node
			// passcode fails CLOSED — enabling it does not open it. Warn so the
			// operator knows to set a passcode (via the web console /
			// APPLY_DEVICE_CONFIG) before the surface is actually reachable.
			// Shell is included here (citadel#763): internal/jobs/shell_command.go
			// gates it on VerifyPasscode the same way Console/Desktop/Files are
			// gated, so the warned set must match the actually-gated set.
			name := services[row].name
			if *services[row].enabled && (name == "Console" || name == "Desktop" || name == "Browser" || name == "Files" || name == "Shell") && !perms.HasPasscode() {
				cc.AddActivity("warning", fmt.Sprintf("%s enabled but no node passcode is set — access stays denied until you set a passcode", name))
			}
		}
	}

	table.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Key() {
		case tcell.KeyEsc:
			cc.inModal = false
			cc.app.SetRoot(cc.rootView, true)
			cc.updatePaneFocus()
			return nil
		case tcell.KeyEnter:
			row, _ := table.GetSelection()
			toggle(row)
			return nil
		case tcell.KeyRune:
			switch event.Rune() {
			case ' ':
				row, _ := table.GetSelection()
				toggle(row)
				return nil
			case '+':
				cc.inModal = false
				cc.app.SetRoot(cc.rootView, true)
				cc.showAddServiceModal()
				return nil
			case 'p', 'P':
				cc.inModal = false
				cc.app.SetRoot(cc.rootView, true)
				cc.showPasscodeModal()
				return nil
			}
		}
		return event
	})

	// Layout: table (left) + detail (right)
	layout := tview.NewFlex().
		AddItem(table, 0, 1, true).
		AddItem(detailView, 0, 1, false)

	cc.app.SetRoot(layout, true)
	cc.app.SetFocus(table)
}

// DetectSystemTailscale checks if system tailscale is running and on the same network
func DetectSystemTailscale(nexusURL string) (running bool, ip, name string, sameNetwork bool) {
	// Try to get tailscale status with a short timeout to avoid blocking the UI
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tailscale", "status", "--json")
	output, err := cmd.Output()
	if err != nil {
		return false, "", "", false
	}

	// Parse JSON properly
	var status struct {
		BackendState string `json:"BackendState"`
		Self         *struct {
			HostName     string   `json:"HostName"`
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
		ControlURL string `json:"ControlURL"`
	}

	if err := json.Unmarshal(output, &status); err != nil {
		// Fallback to string matching for older tailscale versions
		outStr := string(output)
		if !strings.Contains(outStr, `"BackendState":"Running"`) {
			return false, "", "", false
		}
		running = true
		// Try to extract IP from string
		if idx := strings.Index(outStr, `"TailscaleIPs":["`); idx != -1 {
			start := idx + len(`"TailscaleIPs":["`)
			end := strings.Index(outStr[start:], `"`)
			if end > 0 {
				ip = outStr[start : start+end]
			}
		}
		return running, ip, name, false
	}

	// Check if running
	if status.BackendState != "Running" {
		return false, "", "", false
	}
	running = true

	// Extract self info
	if status.Self != nil {
		name = status.Self.HostName
		if len(status.Self.TailscaleIPs) > 0 {
			// Prefer IPv4
			for _, addr := range status.Self.TailscaleIPs {
				if !strings.Contains(addr, ":") { // IPv4
					ip = addr
					break
				}
			}
			if ip == "" {
				ip = status.Self.TailscaleIPs[0]
			}
		}
	}

	// Check if same network by comparing control URL
	if status.ControlURL != "" {
		// Compare control URLs (handle with/without trailing slash, http vs https)
		controlURL := strings.TrimSuffix(status.ControlURL, "/")
		nexusClean := strings.TrimSuffix(nexusURL, "/")

		if controlURL == nexusClean ||
			strings.TrimPrefix(controlURL, "https://") == strings.TrimPrefix(nexusClean, "https://") ||
			strings.Contains(controlURL, strings.TrimPrefix(nexusClean, "https://")) {
			sameNetwork = true
		}
	}

	return running, ip, name, sameNetwork
}
