package cobrowsestream

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"time"
)

const maxDialogTextBytes = 4096

// recordDialog handles CDP's native-dialog event. The browser pauses page
// input while the dialog is open, so the viewer needs a separate answer path.
func (c *cdpClient) recordDialog(raw json.RawMessage) {
	var event struct {
		Type          string `json:"type"`
		Message       string `json:"message"`
		DefaultPrompt string `json:"defaultPrompt"`
	}
	if json.Unmarshal(raw, &event) != nil || !validDialogType(event.Type) {
		_ = c.send("Page.handleJavaScriptDialog", map[string]any{"accept": false})
		return
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		_ = c.send("Page.handleJavaScriptDialog", map[string]any{"accept": false})
		return
	}
	msg := DialogMessage{
		Type:          DialogType,
		Pending:       true,
		ID:            hex.EncodeToString(nonce[:]),
		DialogType:    event.Type,
		Message:       limitDialogText(event.Message),
		DefaultPrompt: limitDialogText(event.DefaultPrompt),
	}
	c.dialogMu.Lock()
	c.pendingDialog = &msg
	c.dialogBusy = false
	c.dialogMu.Unlock()
}

func validDialogType(kind string) bool {
	switch kind {
	case "alert", "confirm", "prompt", "beforeunload":
		return true
	default:
		return false
	}
}

func limitDialogText(text string) string {
	if len(text) > maxDialogTextBytes {
		return text[:maxDialogTextBytes]
	}
	return text
}

func (c *cdpClient) clearDialog() {
	c.dialogMu.Lock()
	c.pendingDialog = nil
	c.dialogBusy = false
	c.dialogMu.Unlock()
}

func (c *cdpClient) dialogSnapshot() DialogMessage {
	c.dialogMu.Lock()
	defer c.dialogMu.Unlock()
	if c.pendingDialog == nil {
		return DialogMessage{Type: DialogType}
	}
	return *c.pendingDialog
}

// decideDialog accepts only the current page attachment's pending dialog.
// The random id prevents answers queued for a previous tab from being reused.
func (c *cdpClient) decideDialog(id, decision, promptText string) string {
	c.dialogMu.Lock()
	if c.pendingDialog == nil || c.pendingDialog.ID != id {
		c.dialogMu.Unlock()
		return "no_pending_dialog"
	}
	if c.dialogBusy {
		c.dialogMu.Unlock()
		return "busy"
	}
	isPrompt := c.pendingDialog.DialogType == "prompt"
	c.dialogBusy = true
	c.dialogMu.Unlock()

	params := map[string]any{"accept": decision == "accept"}
	if decision == "accept" && isPrompt {
		params["promptText"] = promptText
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.command(ctx, "Page.handleJavaScriptDialog", params)
	c.dialogMu.Lock()
	if c.pendingDialog != nil && c.pendingDialog.ID == id {
		c.pendingDialog = nil
	}
	c.dialogBusy = false
	c.dialogMu.Unlock()
	if err != nil {
		return "dialog_unavailable"
	}
	return ""
}

// dismissDialog is called before detaching from a page or losing the viewer.
// The pending decision is dropped locally first, and the browser gets a best
// effort rejection so a page cannot remain blocked by an abandoned prompt.
func (c *cdpClient) dismissDialog() {
	c.dialogMu.Lock()
	pending := c.pendingDialog != nil
	c.pendingDialog = nil
	c.dialogMu.Unlock()
	if pending {
		_ = c.send("Page.handleJavaScriptDialog", map[string]any{"accept": false})
	}
}
