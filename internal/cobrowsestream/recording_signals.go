package cobrowsestream

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsepagesignals"
)

var errRecordingCredentialField = errors.New("recording main frame has a visible credential field")
var errRecordingSignalUnreadable = errors.New("recording main frame signals unreadable")

// verifyRecordingSignals uses the same bounded main-frame script as session
// status. A missing world, exception, null result or malformed flag is unclean.
func verifyRecordingSignals(c *cdpClient, allowedOrigin string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	result, err := c.command(ctx, "Page.getFrameTree", nil)
	if err != nil {
		return fmt.Errorf("%w: %v", errRecordingSignalUnreadable, err)
	}
	tree, _ := result["frameTree"].(map[string]any)
	frame, _ := tree["frame"].(map[string]any)
	id, _ := frame["id"].(string)
	actual := recordingOriginString(frame)
	if id == "" || actual == "" {
		return errRecordingSignalUnreadable
	}
	if actual != allowedOrigin {
		return errRecordingOffOrigin
	}
	world, err := c.command(ctx, "Page.createIsolatedWorld", map[string]any{"frameId": id, "worldName": "citadel-recording-signals"})
	if err != nil {
		return fmt.Errorf("%w: %v", errRecordingSignalUnreadable, err)
	}
	contextID, ok := world["executionContextId"].(float64)
	if !ok || contextID <= 0 {
		return errRecordingSignalUnreadable
	}
	result, err = c.command(ctx, "Runtime.evaluate", map[string]any{
		"expression": cobrowsepagesignals.Script, "contextId": int(contextID), "returnByValue": true,
	})
	if err != nil || result["exceptionDetails"] != nil {
		return fmt.Errorf("%w: evaluate failed", errRecordingSignalUnreadable)
	}
	remote, _ := result["result"].(map[string]any)
	value, _ := remote["value"].(map[string]any)
	password, ok := value["p"].(bool)
	if !ok {
		return errRecordingSignalUnreadable
	}
	if password {
		return errRecordingCredentialField
	}
	return nil
}

func recordingOriginString(frame map[string]any) string {
	raw, _ := frame["url"].(string)
	return recordingOrigin(raw)
}
