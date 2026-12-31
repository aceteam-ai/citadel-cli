package cobrowsestream

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var errRecordingOffOrigin = errors.New("recording main frame left allowed origin")
var errRecordingOriginUnreadable = errors.New("recording main frame origin unreadable")

func recordingOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Opaque != "" {
		return ""
	}
	if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return ""
		}
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func validateRecordingOrigin(raw string) (string, error) {
	origin := recordingOrigin(raw)
	if origin == "" || raw != origin || strings.ContainsAny(raw, "\r\n\t") {
		return "", fmt.Errorf("allowed origin must be an exact HTTP origin")
	}
	return origin, nil
}

// verifyRecordingOrigin reads the top frame from the same CDP target used for
// capture. It never trusts a subframe URL, screencast metadata or a stale
// session status. A missing or malformed reply fails closed.
func verifyRecordingOrigin(parent context.Context, c *cdpClient, allowed string) error {
	ctx, cancel := context.WithTimeout(parent, 750*time.Millisecond)
	defer cancel()
	result, err := c.command(ctx, "Page.getFrameTree", nil)
	if err != nil {
		return fmt.Errorf("%w: %v", errRecordingOriginUnreadable, err)
	}
	tree, _ := result["frameTree"].(map[string]any)
	frame, _ := tree["frame"].(map[string]any)
	raw, _ := frame["url"].(string)
	actual := recordingOrigin(raw)
	if actual == "" {
		return errRecordingOriginUnreadable
	}
	if actual != allowed {
		return errRecordingOffOrigin
	}
	return nil
}
