package docparse

import (
	"context"
	"reflect"
	"testing"
)

// Slice-1 follow-up: the lower clamp. Negative pixel coordinates land on 0,
// and a marker reaching past the page lands on the grid edge.
func TestParseRegionsClampsNegativeCorners(t *testing.T) {
	rp := parseRegions("<|det|>text [-50, -10, 100, 200]<|/det|>x", 200, 100)
	if len(rp.blocks) != 1 || rp.blocks[0].Box == nil {
		t.Fatalf("blocks = %+v", rp.blocks)
	}
	if got, want := *rp.blocks[0].Box, (Box{0, 0, 500, 1000}); got != want {
		t.Errorf("box = %+v, want %+v (negatives to 0, overshoot to the page edge)", got, want)
	}
	// Every corner negative: a degenerate box at the origin, still ordered.
	rp = parseRegions("<|det|>text [-5, -6, -1, -2]<|/det|>x", 10, 10)
	if got, want := *rp.blocks[0].Box, (Box{0, 0, 0, 0}); got != want {
		t.Errorf("all-negative box = %+v, want %+v", got, want)
	}
	if rp.badCoords {
		t.Error("negative coordinates are valid, only clamped")
	}
}

func TestToGridBounds(t *testing.T) {
	for _, c := range []struct{ px, size, want int }{
		{-1, 100, 0}, {0, 100, 0}, {50, 100, 500}, {100, 100, 1000}, {101, 100, 1000},
		{1 << 62, 7, 1000}, {-(1 << 62), 7, 0},
	} {
		if got := toGrid(c.px, c.size); got != c.want {
			t.Errorf("toGrid(%d,%d) = %d, want %d", c.px, c.size, got, c.want)
		}
	}
}

// Slice-1 follow-up: a coordinate too large for an int used to drop that
// block's box silently. The page is now marked degraded.
func TestAdapterOverflowingCoordinateIsDegraded(t *testing.T) {
	content := "<|det|>text [0, 0, 10, 10]<|/det|>fine\n" +
		"<|det|>text [0, 0, 99999999999999999999999, 10]<|/det|>overflow"
	f := newFakeEngine(t, content, "stop")
	resp, err := newAdapter(t, f).Parse(context.Background(), Request{Data: pngBytes(t, 20, 20), ContentType: ContentTypePNG})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Blocks[0].Box == nil || resp.Blocks[1].Box != nil {
		t.Fatalf("boxes = %+v / %+v", resp.Blocks[0].Box, resp.Blocks[1].Box)
	}
	if !resp.Degraded || !reflect.DeepEqual(resp.DegradedReasons, []string{ReasonBadGeometry}) {
		t.Errorf("degraded = %v %v, want bad_geometry only", resp.Degraded, resp.DegradedReasons)
	}
	// An unmeasurable page is a different, already-reported condition.
	f = newFakeEngine(t, "<|det|>text [0, 0, 10, 10]<|/det|>fine", "stop")
	resp, _ = newAdapter(t, f).Parse(context.Background(), Request{Data: webpBytes(), ContentType: ContentTypeWebP})
	if !reflect.DeepEqual(resp.DegradedReasons, []string{ReasonNoGeometry}) {
		t.Errorf("unknown page size reasons = %v", resp.DegradedReasons)
	}
}
