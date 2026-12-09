package docparse

import (
	"regexp"
	"strconv"
	"strings"
)

// regionMarker matches Unlimited-OCR's region header:
//
//	<|det|>TYPE [x1, y1, x2, y2]<|/det|>CONTENT
//
// (docs/ocr-extraction-pipeline.md). TYPE is an open set; coordinates are
// pixels of the submitted image.
var regionMarker = regexp.MustCompile(`<\|det\|>\s*([A-Za-z_][A-Za-z_ -]*?)\s*\[\s*(-?\d+)\s*,\s*(-?\d+)\s*,\s*(-?\d+)\s*,\s*(-?\d+)\s*\]\s*<\|/det\|>`)

// specialToken matches the model's remaining special tokens (end of sentence
// and similar), which come back because the recipe requires
// skip_special_tokens=false. ASCII and fullwidth bars both occur.
var specialToken = regexp.MustCompile(`<[|｜][^<>\n]{1,48}?[|｜]>`)

func stripSpecialTokens(s string) string {
	return specialToken.ReplaceAllString(s, "")
}

// mapBlockType folds an engine's region type into the closed BlockType set.
func mapBlockType(raw string) BlockType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "title", "heading", "header", "sub_title", "subtitle":
		return BlockTitle
	case "text", "paragraph", "list", "list_item":
		return BlockText
	case "table":
		return BlockTable
	case "image", "figure", "picture", "chart":
		return BlockFigure
	case "formula", "equation", "math":
		return BlockFormula
	}
	return BlockOther
}

// regionParse is parseRegions' result.
type regionParse struct {
	blocks []Block
	// hasRegions is false when the output carried no region markers.
	hasRegions bool
	// sawGeometry is true when at least one block got a box.
	sawGeometry bool
	// badCoords is true when a marker's coordinates could not be read (for
	// example a number too large for an int), so that block has no box even
	// though the page size is known. It is distinct from an unknown page size,
	// which drops every box and is reported as no_geometry.
	badCoords bool
}

// parseRegions splits engine output into blocks. imgW/imgH are the page pixel
// size (0 when unknown, in which case boxes are dropped rather than guessed).
func parseRegions(content string, imgW, imgH int) regionParse {
	locs := regionMarker.FindAllStringSubmatchIndex(content, -1)
	if len(locs) == 0 {
		return regionParse{}
	}
	out := regionParse{hasRegions: true}
	if pre := strings.TrimSpace(stripSpecialTokens(content[:locs[0][0]])); pre != "" {
		out.blocks = append(out.blocks, Block{Type: BlockText, Text: pre})
	}
	for i, loc := range locs {
		end := len(content)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		text := strings.TrimSpace(stripSpecialTokens(content[loc[1]:end]))
		b := Block{Type: mapBlockType(content[loc[2]:loc[3]]), Text: text}
		switch box, res := normalizeBox(content, loc, imgW, imgH); res {
		case boxOK:
			b.Box = box
			out.sawGeometry = true
		case boxBadCoords:
			out.badCoords = true
		}
		out.blocks = append(out.blocks, b)
	}
	return out
}

type boxResult int

const (
	boxOK boxResult = iota
	// boxNoPage: the page size is unknown, so pixels cannot be normalized.
	boxNoPage
	// boxBadCoords: a coordinate did not parse as an int.
	boxBadCoords
)

func normalizeBox(content string, loc []int, imgW, imgH int) (*Box, boxResult) {
	if imgW <= 0 || imgH <= 0 {
		return nil, boxNoPage
	}
	var v [4]int
	for i := 0; i < 4; i++ {
		n, err := strconv.Atoi(content[loc[4+2*i]:loc[5+2*i]])
		if err != nil {
			return nil, boxBadCoords
		}
		v[i] = n
	}
	x0, y0, x1, y1 := toGrid(v[0], imgW), toGrid(v[1], imgH), toGrid(v[2], imgW), toGrid(v[3], imgH)
	if x0 > x1 {
		x0, x1 = x1, x0
	}
	if y0 > y1 {
		y0, y1 = y1, y0
	}
	return &Box{X0: x0, Y0: y0, X1: x1, Y1: y1}, boxOK
}

// toGrid maps a pixel coordinate onto 0..GridSize, clamping out-of-page values.
func toGrid(px, size int) int {
	if px < 0 {
		px = 0
	}
	if px > size {
		px = size
	}
	return int(int64(px) * GridSize / int64(size))
}

// coarseBlocks is the fallback when the engine gave no region markers: one
// block per blank-line-separated paragraph, no geometry. A paragraph that is
// a single Markdown heading line becomes a title.
func coarseBlocks(content string) []Block {
	var blocks []Block
	for _, para := range strings.Split(content, "\n\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		if !strings.Contains(para, "\n") && strings.HasPrefix(para, "#") {
			if t := strings.TrimSpace(strings.TrimLeft(para, "#")); t != "" && strings.HasPrefix(strings.TrimLeft(para, "#"), " ") {
				blocks = append(blocks, Block{Type: BlockTitle, Text: t})
				continue
			}
		}
		blocks = append(blocks, Block{Type: BlockText, Text: para})
	}
	return blocks
}

// renderMarkdown renders blocks as Markdown. Table blocks keep the engine's
// table markup verbatim.
func renderMarkdown(blocks []Block) string {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Text == "" {
			continue
		}
		if b.Type == BlockTitle {
			parts = append(parts, "# "+b.Text)
			continue
		}
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n\n")
}
