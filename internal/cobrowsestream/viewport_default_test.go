package cobrowsestream

import "testing"

func TestDefaultStreamSizeFitsDesktopViewport(t *testing.T) {
	var c Config
	c.applyDefaults()
	if c.MaxWidth != 1440 || c.MaxHeight != 900 {
		t.Fatalf("default stream limit = %d x %d, want 1440 x 900", c.MaxWidth, c.MaxHeight)
	}
	c = Config{MaxWidth: 1024, MaxHeight: 768}
	c.applyDefaults()
	if c.MaxWidth != 1024 || c.MaxHeight != 768 {
		t.Fatalf("explicit stream limit changed: %d x %d", c.MaxWidth, c.MaxHeight)
	}
}
