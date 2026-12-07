package docparse

import (
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func hasReason(r docLangResult, reason string) bool {
	for _, got := range r.reasons() {
		if got == reason {
			return true
		}
	}
	return false
}

// A synthetic page (testdata/granite_page.doclang) covering every handled
// element: Markdown against a golden file, and each block's type and box.
func TestDocLangFixturePage(t *testing.T) {
	r := parseDocLang(readFixture(t, "granite_page.doclang"), docLangOptions{})
	if got, want := r.markdown, strings.TrimRight(readFixture(t, "granite_page.md"), "\n"); got != want {
		t.Errorf("markdown =\n%s\nwant\n%s", got, want)
	}
	type tb struct {
		typ BlockType
		box Box
	}
	want := []tb{
		{BlockOther, Box{20, 10, 980, 40}},      // page header: kept as a block, not in Markdown
		{BlockTitle, Box{100, 60, 900, 120}},    // title
		{BlockTitle, Box{100, 140, 500, 180}},   // section header level 1
		{BlockText, Box{100, 200, 900, 320}},    // text with <br> and an entity
		{BlockTitle, Box{100, 340, 500, 370}},   // section header level 2
		{BlockText, Box{100, 380, 900, 460}},    // nested list
		{BlockTable, Box{100, 480, 900, 640}},   // OTSL table
		{BlockFormula, Box{200, 660, 800, 720}}, // formula
		{BlockFigure, Box{100, 740, 900, 900}},  // picture with caption
		{BlockOther, Box{100, 950, 900, 990}},   // code
		{BlockOther, Box{20, 992, 980, 1000}},   // page footer
	}
	if len(r.blocks) != len(want) {
		t.Fatalf("%d blocks, want %d: %+v", len(r.blocks), len(want), r.blocks)
	}
	for i, w := range want {
		b := r.blocks[i]
		if b.Type != w.typ || b.Box == nil || *b.Box != w.box {
			t.Errorf("block %d = %s %+v, want %s %+v", i, b.Type, b.Box, w.typ, w.box)
		}
	}
	if len(r.reasons()) != 0 || !r.sawGeometry {
		t.Errorf("clean page degraded: %v geometry=%v", r.reasons(), r.sawGeometry)
	}
	if strings.Contains(r.markdown, "Synthetic Co.") || strings.Contains(r.markdown, "Page 1") {
		t.Errorf("page furniture leaked into Markdown")
	}
	// The table block keeps the engine's own cell markup.
	if got := r.blocks[6].Text; !strings.HasPrefix(got, "<fcel>Year<fcel>Revenue<nl>") || !strings.Contains(got, "<ecel>") {
		t.Errorf("table text = %q", got)
	}
}

func TestDocLangLocationMapping(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		res     int
		box     *Box
		badGeom bool
	}{
		{"default 500 grid", "<text><loc_0><loc_0><loc_500><loc_250>x</text>", 0, &Box{0, 0, 1000, 500}, false},
		{"explicit 1000 grid", "<text><loc_100><loc_200><loc_300><loc_400>x</text>", 1000, &Box{100, 200, 300, 400}, false},
		{"reversed corners are ordered", "<text><loc_300><loc_400><loc_100><loc_200>x</text>", 1000, &Box{100, 200, 300, 400}, false},
		{"past the grid clamps and degrades", "<text><loc_0><loc_0><loc_900><loc_10>x</text>", 500, &Box{0, 0, 1000, 20}, true},
		{"three tokens: no box", "<text><loc_1><loc_2><loc_3>x</text>", 0, nil, true},
		{"five tokens: no box", "<text><loc_1><loc_2><loc_3><loc_4><loc_5>x</text>", 0, nil, true},
		{"no tokens: no box, not bad", "<text>x</text>", 0, nil, false},
		{"integer overflow drops the box", "<text><loc_1><loc_2><loc_3><loc_99999999999999999999999>x</text>", 0, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := parseDocLang(c.in, docLangOptions{Resolution: c.res})
			if len(r.blocks) != 1 {
				t.Fatalf("blocks = %+v", r.blocks)
			}
			if !reflect.DeepEqual(r.blocks[0].Box, c.box) {
				t.Errorf("box = %+v, want %+v", r.blocks[0].Box, c.box)
			}
			if r.badGeometry != c.badGeom {
				t.Errorf("badGeometry = %v, want %v", r.badGeometry, c.badGeom)
			}
		})
	}
}

func TestDocLangUnknownTagsDegradeToText(t *testing.T) {
	// Unknown tag inside a text element: its text stays in the paragraph.
	r := parseDocLang("<text><loc_0><loc_0><loc_5><loc_5>keep <wiggle>this</wiggle> text</text>", docLangOptions{})
	if len(r.blocks) != 1 || r.blocks[0].Text != "keep this text" || !r.unknownTags {
		t.Fatalf("inline unknown: %+v unknown=%v", r.blocks, r.unknownTags)
	}
	// Unknown block-level wrapper: its known children are still parsed, and
	// loose text becomes a text block.
	r = parseDocLang("<gizmo>loose<text>inside</text></gizmo>", docLangOptions{})
	if !r.unknownTags || len(r.blocks) != 2 || r.blocks[0].Text != "loose" || r.blocks[1].Text != "inside" {
		t.Fatalf("block unknown: %+v unknown=%v", r.blocks, r.unknownTags)
	}
	if !hasReason(r, ReasonUnknownTags) {
		t.Errorf("reasons = %v", r.reasons())
	}
	// Unknown tag inside a picture is noted even though picture ignores it.
	r = parseDocLang("<picture><mystery>x</mystery></picture>", docLangOptions{})
	if !r.unknownTags {
		t.Errorf("unknown tag in picture not noted")
	}
	// A fully known page has no such reason.
	if r := parseDocLang("<text>a</text><title>b</title>", docLangOptions{}); r.unknownTags {
		t.Errorf("known tags flagged unknown")
	}
}

func TestDocLangMalformedMarkupDegradesAndKeepsText(t *testing.T) {
	cases := map[string]string{
		"unclosed":        "<text>abc",
		"stray close":     "<text>abc</text></nope>",
		"mismatch":        "<text><list_item>abc</text>",
		"lone angle":      "<text>a < b and c > d</text>",
		"unterminated":    "<text>abc <loc_1",
		"empty tag name":  "<>x</>",
		"close attribute": "</text junk>",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			r := parseDocLang(in, docLangOptions{}) // must not panic
			if strings.Contains(strings.Join(blockTexts(r), "|"), "<text>") {
				t.Errorf("raw markup leaked: %v", blockTexts(r))
			}
			switch name {
			case "lone angle":
				if len(r.blocks) != 1 || r.blocks[0].Text != "a < b and c > d" || r.malformed {
					t.Errorf("a bare angle bracket is text: %+v malformed=%v", r.blocks, r.malformed)
				}
			case "unclosed", "stray close", "mismatch":
				if !r.malformed {
					t.Errorf("not flagged malformed")
				}
				if len(r.blocks) == 0 || !strings.Contains(r.blocks[0].Text, "abc") {
					t.Errorf("text lost: %+v", r.blocks)
				}
			}
		})
	}
	// A page cut off at the token limit is expected to end mid-element.
	r := parseDocLang("<text>cut off", docLangOptions{Truncated: true})
	if r.malformed || len(r.blocks) != 1 || r.blocks[0].Text != "cut off" {
		t.Errorf("truncated page: %+v malformed=%v", r.blocks, r.malformed)
	}
}

func blockTexts(r docLangResult) []string {
	out := make([]string, len(r.blocks))
	for i, b := range r.blocks {
		out[i] = b.Text
	}
	return out
}

func TestDocLangPlainTextHasNoMarkup(t *testing.T) {
	r := parseDocLang("Just words.\n\nA second paragraph.<end_of_utterance>", docLangOptions{})
	if !r.plainText || len(r.blocks) != 2 || r.sawGeometry {
		t.Fatalf("plain: %+v", r)
	}
	if r := parseDocLang("  <|end_of_text|> ", docLangOptions{}); len(r.blocks) != 0 || r.markdown != "" || r.plainText {
		t.Errorf("blank output: %+v", r)
	}
}

func TestDocLangTables(t *testing.T) {
	in := "<otsl><loc_0><loc_0><loc_500><loc_500>" +
		"<ched>A<ched>B<ched>C<nl>" +
		"<fcel>1<lcel><fcel>3<nl>" + // merged cell leaves an empty one
		"<fcel>4<ucel><xcel><nl>" +
		"<fcel>5<nl>" + // short row is padded
		"</otsl>"
	r := parseDocLang(in, docLangOptions{})
	want := "| A | B | C |\n| --- | --- | --- |\n| 1 |  | 3 |\n| 4 |  |  |\n| 5 |  |  |"
	if r.markdown != want {
		t.Errorf("markdown =\n%s\nwant\n%s", r.markdown, want)
	}
	if len(r.blocks) != 1 || r.blocks[0].Type != BlockTable || r.blocks[0].Box == nil {
		t.Errorf("blocks = %+v", r.blocks)
	}
	// An empty table makes no block.
	if r := parseDocLang("<otsl></otsl>", docLangOptions{}); len(r.blocks) != 0 {
		t.Errorf("empty table block: %+v", r.blocks)
	}
	// A table wrapper holding an otsl takes its geometry from the inner one.
	r = parseDocLang("<table><otsl><loc_0><loc_0><loc_100><loc_100><fcel>x<nl></otsl></table>", docLangOptions{})
	if len(r.blocks) != 1 || r.blocks[0].Box == nil {
		t.Errorf("wrapped table: %+v", r.blocks)
	}
}

func TestDocLangLists(t *testing.T) {
	r := parseDocLang("<ordered_list><list_item>a</list_item><list_item>b <bold>c</bold></list_item></ordered_list>", docLangOptions{})
	if r.markdown != "1. a\n2. b c" {
		t.Errorf("ordered = %q", r.markdown)
	}
	// Bare items in a row are one list; a block between ends the run.
	r = parseDocLang("<list_item>x</list_item><list_item>y</list_item><text>t</text><list_item>z</list_item>", docLangOptions{})
	if got := blockTexts(r); !reflect.DeepEqual(got, []string{"- x\n- y", "t", "- z"}) {
		t.Errorf("bare items = %q", got)
	}
	// With no list-level locs the list's box is the union of its items'.
	r = parseDocLang("<unordered_list><list_item><loc_0><loc_10><loc_100><loc_20>a</list_item><list_item><loc_5><loc_30><loc_200><loc_40>b</list_item></unordered_list>", docLangOptions{Resolution: 1000})
	if len(r.blocks) != 1 || r.blocks[0].Box == nil || *r.blocks[0].Box != (Box{0, 10, 200, 40}) {
		t.Errorf("union box = %+v", r.blocks)
	}
}

func TestDocLangHeadingsCodeAndFormula(t *testing.T) {
	r := parseDocLang("<section_header_level_9>deep</section_header_level_9><section_header>plain</section_header><title>T</title>", docLangOptions{})
	if r.markdown != "###### deep\n\n## plain\n\n# T" {
		t.Errorf("headings = %q", r.markdown)
	}
	// A code body holding backtick fences gets a longer fence.
	r = parseDocLang("<code>a\n```\nb</code>", docLangOptions{})
	if !strings.HasPrefix(r.markdown, "````\n") || !strings.HasSuffix(r.markdown, "\n````") {
		t.Errorf("code = %q", r.markdown)
	}
	r = parseDocLang("<formula>a &lt; b</formula>", docLangOptions{})
	if r.blocks[0].Type != BlockFormula || r.blocks[0].Text != "a < b" {
		t.Errorf("formula = %+v", r.blocks)
	}
}

// Hostile input is bounded work and never a panic.
func TestDocLangHostileInputIsBounded(t *testing.T) {
	cases := map[string]string{
		"deep nesting":          strings.Repeat("<text>", 50_000) + "bottom",
		"deep list nesting":     strings.Repeat("<unordered_list><list_item>", 5_000) + "x",
		"unclosed everything":   strings.Repeat("<title><text><list_item>", 20_000),
		"huge block count":      strings.Repeat("<text>x</text>", 300_000),
		"huge node count":       strings.Repeat("<fcel>", 1_000_000),
		"one huge table":        "<otsl>" + strings.Repeat("<fcel>x", 200_000) + "<nl>" + strings.Repeat("<fcel>y<nl>", 150_000) + "</otsl>",
		"only angle brackets":   strings.Repeat("<", 2_000_000),
		"angle then letter":     strings.Repeat("<a", 1_000_000),
		"huge attribute":        "<text " + strings.Repeat("x", 3_000_000) + ">y</text>",
		"huge tag name":         "<" + strings.Repeat("z", 3_000_000) + ">y",
		"loc flood":             "<text>" + strings.Repeat("<loc_1>", 1_000_000) + "x</text>",
		"huge loc number":       "<text><loc_" + strings.Repeat("9", 100_000) + ">x</text>",
		"close flood":           strings.Repeat("</text>", 1_000_000),
		"mismatched close deep": strings.Repeat("<text>", 100) + strings.Repeat("</b>", 100_000),
		"nul and utf8 junk":     "<text>\x00\xff\xfe<\x00>\xc3\x28</text>",
		// Text runs interleaved with tokens that add no node of their own:
		// each must cost bounded work, not a copy of everything so far.
		"stray close between text": strings.Repeat("</x>a", MaxOutputBytes/5),
		"loc between text":         "<text>" + strings.Repeat("<loc_1>a", MaxOutputBytes/8) + "</text>",
		"dropped open between text": strings.Repeat("<text>", maxDocLangDepth+1) +
			strings.Repeat("<x>a", MaxOutputBytes/4),
		"entity run": "<text>" + strings.Repeat("&amp;", MaxOutputBytes/5) + "</text>",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if len(in) > MaxOutputBytes {
				in = in[:MaxOutputBytes]
			}
			start := time.Now()
			r := parseDocLang(in, docLangOptions{})
			if d := time.Since(start); d > 5*time.Second { // linear work does this in well under a second
				t.Errorf("took %v", d)
			}
			if len(r.blocks) > MaxBlocks+1 {
				t.Errorf("%d blocks escape the cap", len(r.blocks))
			}
			if name == "huge block count" && !r.overflow {
				t.Errorf("overflow not reported")
			}
			if name == "deep nesting" && !r.malformed {
				t.Errorf("depth bound not reported as malformed")
			}
		})
	}
}

// A deterministic stream of random tag soup never panics and stays bounded.
func TestDocLangRandomTagSoup(t *testing.T) {
	rng := rand.New(rand.NewSource(2298))
	atoms := []string{"<text>", "</text>", "<title>", "</title>", "<otsl>", "</otsl>", "<fcel>", "<nl>", "<ecel>", "<lcel>",
		"<list_item>", "</list_item>", "<unordered_list>", "</unordered_list>", "<picture>", "</picture>", "<caption>", "</caption>",
		"<loc_1>", "<loc_250>", "<loc_9999999999999999999999>", "<", ">", "</", "/>", "&amp;", "&bogus;", "word ", "\n\n", "`", "|",
		"<section_header_level_3>", "</section_header_level_3>", "<code>", "</code>", "<unknown_tag>", "<doclang>", "</doclang>",
		"<end_of_utterance>", "<|end_of_text|>", "<formula>", "</formula>", "<x/>", "<br/>",
		`<location value="1"/>`, `<location value="250"/>`, `<location value="x"/>`, `<location value="-3"/>`, "<location/>", "</location>",
		`<layer value="furniture"/>`, `<heading level="2">`, "</heading>", `<heading level="x">`,
		"<list>", `<list class="ordered">`, "</list>", "<ldiv>", "</ldiv>", "<ldiv/>", "<marker>", "</marker>", "<page_header>", "</page_header>"}
	for i := 0; i < 3000; i++ {
		var sb strings.Builder
		for j, n := 0, rng.Intn(60); j < n; j++ {
			sb.WriteString(atoms[rng.Intn(len(atoms))])
		}
		in := sb.String()
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("panic on %q: %v", in, p)
				}
			}()
			r := parseDocLang(in, docLangOptions{Truncated: i%2 == 0})
			if len(r.blocks) > MaxBlocks+1 {
				t.Fatalf("block cap escaped on %q", in)
			}
			for _, b := range r.blocks {
				if b.Box != nil && (b.Box.X0 > b.Box.X1 || b.Box.Y0 > b.Box.Y1 || b.Box.X1 > GridSize || b.Box.Y1 > GridSize || b.Box.X0 < 0 || b.Box.Y0 < 0) {
					t.Fatalf("bad box %+v on %q", b.Box, in)
				}
			}
		}()
	}
}

func TestDocLangScanTag(t *testing.T) {
	cases := []struct {
		in      string
		name    string
		closing bool
		self    bool
		n       int
		ok      bool
	}{
		{"<text>", "text", false, false, 6, true},
		{"</Text>", "text", true, false, 7, true},
		{"<br/>", "br", false, true, 5, true},
		{`<a href="x">`, "a", false, false, 12, true},
		{"< text>", "", false, false, 0, false},
		{"<1x>", "", false, false, 0, false},
		{"<text", "", false, false, 0, false},
		{"<text <b>", "", false, false, 0, false},
		{"<|end_of_text|>", "", false, false, 0, false},
		{`<location value="50"/>`, "location", false, true, 22, true},
		{`<heading level="2">`, "heading", false, false, 19, true},
		{`</location value="1">`, "", false, false, 0, false},
	}
	for _, c := range cases {
		name, closing, self, n, ok := scanTag(c.in)
		if name != c.name || closing != c.closing || self != c.self || n != c.n || ok != c.ok {
			t.Errorf("scanTag(%q) = %q %v %v %d %v", c.in, name, closing, self, n, ok)
		}
	}
	if d, ok := locDigits("loc_042"); !ok || d != "042" {
		t.Errorf("locDigits = %q %v", d, ok)
	}
	for _, bad := range []string{"loc_", "loc_x1", "location_1", "loc_-1"} {
		if _, ok := locDigits(bad); ok {
			t.Errorf("locDigits(%q) accepted", bad)
		}
	}
}

// parseWithin runs parseDocLang and fails the test if it has not returned in d.
// A quadratic regression would otherwise hang the whole test binary for
// minutes; this turns it into a prompt failure.
func parseWithin(t *testing.T, in string, d time.Duration) docLangResult {
	t.Helper()
	done := make(chan docLangResult, 1)
	go func() { done <- parseDocLang(in, docLangOptions{}) }()
	select {
	case r := <-done:
		return r
	case <-time.After(d):
		t.Fatalf("parseDocLang on %d bytes still running after %v", len(in), d)
		return docLangResult{}
	}
}

func countNodes(n *dlNode) int {
	c := 1
	for _, ch := range n.children {
		c += countNodes(ch)
	}
	return c
}

// The depth cap is what keeps the close-tag search short: a close tag walks the
// open-element stack, so without the cap, many opens followed by many close
// tags that match nothing is quadratic (100k opens x 800k closes). With the cap
// the stack never exceeds maxDocLangDepth and this takes milliseconds.
func TestDocLangDepthCapKeepsCloseTagSearchLinear(t *testing.T) {
	in := strings.Repeat("<text>", 100_000) + strings.Repeat("</b>", 800_000)
	if len(in) > MaxOutputBytes {
		t.Fatalf("fixture is %d bytes, over the %d the adapter would ever pass in", len(in), MaxOutputBytes)
	}
	start := time.Now()
	r := parseWithin(t, in, 2*time.Second)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	if !r.malformed {
		t.Error("dropped opens and stray closes must degrade the page as malformed")
	}
	if len(r.blocks) > MaxBlocks+1 {
		t.Errorf("%d blocks", len(r.blocks))
	}
	// The same bound holds for the tree itself.
	tree := buildDocLangTree(in, false)
	depth := 0
	for n := tree.root; len(n.children) > 0 && n.children[len(n.children)-1].name != ""; n = n.children[len(n.children)-1] {
		depth++
	}
	if depth > maxDocLangDepth {
		t.Errorf("tree depth %d exceeds the cap %d", depth, maxDocLangDepth)
	}
}

// 600k void tokens fit in 3.6 MB, well past the node cap, so the cap (not the
// input size) is what bounds the tree. The cap's value is pinned here as a
// literal: raising it widens the per-page memory and work bound.
func TestDocLangNodeCapIsReachableAndBoundsTheTree(t *testing.T) {
	in := "<otsl>" + strings.Repeat("<fcel>", 600_000) + "</otsl>"
	if len(in) > MaxOutputBytes {
		t.Fatalf("fixture is %d bytes, over %d", len(in), MaxOutputBytes)
	}
	tree := buildDocLangTree(in, false)
	if !tree.malformed {
		t.Error("hitting the node cap must degrade the page as malformed")
	}
	if got := countNodes(tree.root); got > 200_000+2 { // root and the otsl element sit outside the count
		t.Errorf("tree has %d nodes, want at most 200000 (the cap)", got)
	}
	if maxDocLangNodes != 200_000 {
		t.Errorf("maxDocLangNodes = %d; changing the cap is a deliberate change to this test", maxDocLangNodes)
	}
	r := parseWithin(t, in, 2*time.Second)
	if !r.malformed {
		t.Error("parse result not malformed at the node cap")
	}
	// Text runs count toward the cap too.
	tree = buildDocLangTree(strings.Repeat("</x>a", MaxOutputBytes/5), false)
	if got := countNodes(tree.root); got > 200_000+1 {
		t.Errorf("text-run tree has %d nodes", got)
	}
}
