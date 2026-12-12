package jobs

import (
	"fmt"
	"strconv"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const (
	cobrowseViewportWidthKey  = "viewport_width"
	cobrowseViewportHeightKey = "viewport_height"
)

// parseCobrowseViewport treats absent fields as the old default on start.
// Every explicit resize must provide both decimal CSS pixel dimensions.
func parseCobrowseViewport(payload map[string]string, required bool) (int, int, bool, error) {
	rawWidth, hasWidth := payload[cobrowseViewportWidthKey]
	rawHeight, hasHeight := payload[cobrowseViewportHeightKey]
	if !hasWidth && !hasHeight && !required {
		return 0, 0, false, nil
	}
	if !hasWidth || !hasHeight {
		return 0, 0, false, fmt.Errorf("viewport requires both 'viewport_width' and 'viewport_height'")
	}
	width, werr := strconv.Atoi(rawWidth)
	height, herr := strconv.Atoi(rawHeight)
	if werr != nil || herr != nil {
		return 0, 0, false, fmt.Errorf("viewport dimensions must be decimal integers")
	}
	if err := platform.ValidateCobrowseViewport(width, height); err != nil {
		return 0, 0, false, err
	}
	return width, height, true, nil
}
