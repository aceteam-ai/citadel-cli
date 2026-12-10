package controlcenter

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

const (
	sharingModalGrantsCopy  = "Sharing grants job pinning, status, and read surfaces on this node."
	sharingModalNoShellCopy = "It does not grant shell or desktop control: those still need a separate per-node grant approved on the node."
	sharingLoadTimeout      = 5 * time.Second
	sharingMaxErrorRunes    = 300
)

// SharingOrg is one organization in the sharing GET response.
type SharingOrg struct {
	ID   string
	Name string
}

// Display is the name, or the id when the response omitted a name. Names are
// preferred in the node view; the remove list keeps the id to stay unambiguous.
func (o SharingOrg) Display() string {
	if o.Name != "" {
		return o.Name
	}
	return o.ID
}

// removeLabel is rendered by a tview list, which interprets color tags, so
// both parts go through safeSharingText (control-byte strip and tview.Escape).
func (o SharingOrg) removeLabel() string {
	if o.Name == "" {
		return safeSharingText(o.ID)
	}
	return fmt.Sprintf("%s (%s)", safeSharingText(o.Name), safeSharingText(o.ID))
}

// SharingInfo is the display projection of the sharing GET response. Owner
// comes from local enrollment state; Orgs come from the same GET response.
type SharingInfo struct {
	Owner string
	Orgs  []SharingOrg
}

// safeSharingText strips control bytes and bounds peer/server-provided text
// before it reaches a dynamic-color TextView.
func safeSharingText(text string) string {
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if len([]rune(text)) > sharingMaxErrorRunes {
		text = string([]rune(text)[:sharingMaxErrorRunes])
	}
	return tview.Escape(text)
}

// renderSharingSection renders the node-view sharing block. It is pure so the
// loading, error and loaded states are testable without the event loop.
func renderSharingSection(info *SharingInfo, err error, loading bool) string {
	var sb strings.Builder
	sb.WriteString("\n[yellow::b]Sharing[-:-:-]\n")
	if loading {
		sb.WriteString("[gray]Sharing: loading...[-]\n")
		return sb.String()
	}
	if err != nil {
		fmt.Fprintf(&sb, "[red]Sharing: %s[-]\n", safeSharingText(err.Error()))
		return sb.String()
	}
	owner := "unknown"
	if info != nil && info.Owner != "" {
		owner = info.Owner
	}
	fmt.Fprintf(&sb, "[yellow]Owner:[-] %s\n", safeSharingText(owner))
	if info == nil || len(info.Orgs) == 0 {
		sb.WriteString("[yellow]Shared with:[-] [gray]none[-]\n")
	} else {
		names := make([]string, 0, len(info.Orgs))
		for _, org := range info.Orgs {
			names = append(names, org.Display())
		}
		fmt.Fprintf(&sb, "[yellow]Shared with:[-] %s\n", safeSharingText(strings.Join(names, ", ")))
	}
	sb.WriteString("\n[gray]" + safeSharingText(sharingModalGrantsCopy) + "[-]\n")
	sb.WriteString("[gray]" + safeSharingText(sharingModalNoShellCopy) + "[-]\n")
	return sb.String()
}

// renderSharingModal is renderSharingSection plus the add/remove affordances.
func renderSharingModal(info *SharingInfo, err error, loading bool) string {
	var sb strings.Builder
	sb.WriteString("[yellow::b]Node Sharing[-:-:-]\n")
	sb.WriteString(renderSharingSection(info, err, loading))
	if !loading {
		sb.WriteString("\n[white::b]a[-:-:-] Add organization   [white::b]x[-:-:-] Remove organization   [white::b]Esc[-:-:-] Close\n")
	}
	return sb.String()
}

func (cc *ControlCenter) sharingSnapshot() *SharingInfo {
	cc.sharingMu.Lock()
	defer cc.sharingMu.Unlock()
	if cc.sharingInfo == nil {
		return nil
	}
	copyValue := *cc.sharingInfo
	copyValue.Orgs = append([]SharingOrg(nil), cc.sharingInfo.Orgs...)
	return &copyValue
}

func (cc *ControlCenter) setSharingInfo(info *SharingInfo) {
	cc.sharingMu.Lock()
	defer cc.sharingMu.Unlock()
	cc.sharingInfo = info
}

func (cc *ControlCenter) closeSharingModal() {
	cc.inModal = false
	cc.app.SetRoot(cc.rootView, true)
	cc.updatePaneFocus()
}

// loadSharingInto opens nothing: it fetches on a worker goroutine with a
// short timeout and updates the given view through QueueUpdateDraw.
func (cc *ControlCenter) loadSharingInto(view *tview.TextView, render func(*SharingInfo, error, bool) string) {
	if cc.sharing.Load == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sharingLoadTimeout)
		defer cancel()
		info, err := cc.sharing.Load(ctx)
		if err == nil {
			cc.setSharingInfo(info)
		}
		cc.app.QueueUpdateDraw(func() {
			view.SetText(render(info, err, false))
		})
	}()
}

// showSharingModal opens immediately with a loading line, then fills in the
// result. Add and remove run off the UI goroutine and reopen the same view
// with the server's re-read state.
func (cc *ControlCenter) showSharingModal() {
	if cc.sharing.Load == nil {
		cc.showInfoModal("Node Sharing", "Node sharing is unavailable in this build.")
		return
	}
	cc.inModal = true
	view := tview.NewTextView().SetDynamicColors(true).SetText(renderSharingModal(nil, nil, true))
	view.SetBorder(true).SetTitle(" Node Sharing ")
	view.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Rune() {
		case 'a':
			cc.showSharingAddModal()
			return nil
		case 'x':
			cc.showSharingRemoveModal()
			return nil
		}
		cc.closeSharingModal()
		return nil
	})
	cc.app.SetRoot(view, true)
	cc.app.SetFocus(view)
	cc.loadSharingInto(view, renderSharingModal)
}

// showSharingAddModal prompts for an organization uuid. Organization names
// are not accepted: the sharing route takes ids, and names come from GET.
func (cc *ControlCenter) showSharingAddModal() {
	cc.inModal = true
	input := tview.NewInputField().
		SetLabel("Organization UUID: ").
		SetFieldWidth(46)
	input.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		switch event.Key() {
		case tcell.KeyEsc:
			cc.closeSharingModal()
			return nil
		case tcell.KeyEnter:
			orgID := strings.TrimSpace(input.GetText())
			cc.closeSharingModal()
			if orgID == "" {
				cc.AddActivity("error", "No organization id entered")
				return nil
			}
			cc.runSharingChange(true, orgID)
			return nil
		}
		return event
	})

	flex := tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(nil, 1, 0, false).
		AddItem(input, 1, 0, true).
		AddItem(nil, 1, 0, false).
		AddItem(tview.NewTextView().SetText("[yellow]Enter[-] share  [yellow]Esc[-] cancel").SetDynamicColors(true).SetTextAlign(tview.AlignCenter), 1, 0, false)
	flex.SetBorder(true).SetTitle(" Share With Organization ")
	cc.app.SetRoot(flex, true)
	cc.app.SetFocus(input)
}

// showSharingRemoveModal lists the current shared organizations. Selecting
// one removes it; the actual write runs in a goroutine.
func (cc *ControlCenter) showSharingRemoveModal() {
	current := cc.sharingSnapshot()
	if current == nil || len(current.Orgs) == 0 {
		cc.showInfoModal("Node Sharing", "This node is not shared with any other organization.")
		return
	}
	items := make([]string, 0, len(current.Orgs))
	byLabel := make(map[string]string, len(current.Orgs))
	for _, org := range current.Orgs {
		label := org.removeLabel()
		items = append(items, label)
		byLabel[label] = org.ID
	}
	cc.showListModal("Remove Sharing", items, func(selected string) {
		cc.runSharingChange(false, byLabel[selected])
	})
}

func (cc *ControlCenter) runSharingChange(add bool, orgID string) {
	if add && cc.sharing.Add == nil {
		cc.showInfoModal("Node Sharing", "Sharing add is unavailable in this build.")
		return
	}
	if !add && cc.sharing.Remove == nil {
		cc.showInfoModal("Node Sharing", "Sharing remove is unavailable in this build.")
		return
	}
	cc.AddActivity("info", "Updating node sharing...")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var info *SharingInfo
		var err error
		if add {
			info, err = cc.sharing.Add(ctx, orgID)
		} else {
			info, err = cc.sharing.Remove(ctx, orgID)
		}
		if err == nil {
			cc.setSharingInfo(info)
		}
		cc.app.QueueUpdateDraw(func() {
			if err != nil {
				cc.showInfoModal("Node Sharing", "[red]Sharing update failed:[-] "+safeSharingText(err.Error()))
				return
			}
			cc.AddActivity("success", "Node sharing updated")
			cc.showSharingModal()
		})
	}()
}
