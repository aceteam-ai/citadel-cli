package docparse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// testdata/doclang-v2 holds the raw `content` string of real replies from the
// granite-docling engine (Granite Docling V2, both model sizes) to the bundled
// synthetic sample pages: scripts/testdata/granite-docling-sample-page.png and
// internal/docparse/bench/sample/page-0*.png. The pages are synthetic, so the
// replies are safe to keep. Each has a golden Markdown file (.md) and a block
// summary (.blocks). Regenerate the goldens after a deliberate parser change
// with UPDATE_DOCLANG_GOLDEN=1 and review the diff.

var docLangV2Pages = []string{
	"granite-docling-sample-page", "page-01-memo", "page-02-table", "page-03-checklist", "page-04-mixed",
}

var docLangV2Sizes = []string{"2b", "500m"}

func docLangV2Names() []string {
	var out []string
	for _, size := range docLangV2Sizes {
		for _, page := range docLangV2Pages {
			out = append(out, size+"-"+page)
		}
	}
	return out
}

func readV2Fixture(t *testing.T, name string) string {
	t.Helper()
	return strings.TrimSpace(readFixture(t, "doclang-v2/"+name+".doclang"))
}

// blockSummary is one line per block: type, box on the 0..1000 grid, text.
func blockSummary(blocks []Block) string {
	var sb strings.Builder
	for _, b := range blocks {
		box := "none"
		if b.Box != nil {
			box = fmt.Sprintf("%d,%d,%d,%d", b.Box.X0, b.Box.Y0, b.Box.X1, b.Box.Y1)
		}
		fmt.Fprintf(&sb, "%s [%s] %q\n", b.Type, box, b.Text)
	}
	return sb.String()
}

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "doclang-v2", name)
	if os.Getenv("UPDATE_DOCLANG_GOLDEN") == "1" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs from the golden file:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

// Every captured reply parses with geometry on every block, no unknown tags
// and no degraded reason, and matches its goldens.
func TestDocLangV2Fixtures(t *testing.T) {
	for _, name := range docLangV2Names() {
		t.Run(name, func(t *testing.T) {
			r := parseDocLang(readV2Fixture(t, name), docLangOptions{})
			if got := r.reasons(); len(got) != 0 {
				t.Errorf("degraded: %v", got)
			}
			if r.unknownTags || r.malformed || r.badGeometry || r.plainText || r.overflow {
				t.Errorf("flags: unknown=%v malformed=%v bad=%v plain=%v overflow=%v",
					r.unknownTags, r.malformed, r.badGeometry, r.plainText, r.overflow)
			}
			if !r.sawGeometry || len(r.blocks) == 0 {
				t.Fatalf("geometry=%v blocks=%d", r.sawGeometry, len(r.blocks))
			}
			for i, b := range r.blocks {
				if b.Box == nil {
					t.Errorf("block %d (%s %q) has no box", i, b.Type, b.Text)
					continue
				}
				if b.Box.X0 >= b.Box.X1 || b.Box.Y0 >= b.Box.Y1 || b.Box.X1 > GridSize || b.Box.Y1 > GridSize {
					t.Errorf("block %d box %+v is not a proper box on the grid", i, *b.Box)
				}
			}
			checkGolden(t, name+".md", r.markdown+"\n")
			checkGolden(t, name+".blocks", blockSummary(r.blocks))
		})
	}
}

// The corner order is x1, y1, x2, y2, not x1, x2, y1, y2: in every location
// group of the real replies the third value is not left of the first and the
// fourth is not above the second, with no swapping needed. The pages are
// 800x1040 and the grid is 500 on both axes, so a text line is wider than tall.
func TestDocLangV2LocationOrderIsX1Y1X2Y2(t *testing.T) {
	re := regexp.MustCompile(`<location value="(\d+)"/>`)
	groups := 0
	for _, name := range docLangV2Names() {
		m := re.FindAllStringSubmatch(readV2Fixture(t, name), -1)
		if len(m)%4 != 0 {
			t.Fatalf("%s: %d location tokens, not a multiple of four", name, len(m))
		}
		for i := 0; i < len(m); i += 4 {
			var v [4]int
			for k := range v {
				v[k], _ = strconv.Atoi(m[i+k][1])
			}
			if v[2] < v[0] || v[3] < v[1] || v[2]-v[0] < v[3]-v[1] {
				t.Errorf("%s: group %v is not x1,y1,x2,y2 of a text-shaped box", name, v)
			}
			if v[2] > 500 || v[3] > 500 {
				t.Errorf("%s: group %v is off the 500 grid", name, v)
			}
			groups++
		}
	}
	if groups < 50 {
		t.Errorf("only %d groups checked", groups)
	}
	// And the walker reads them that way, scaling 500 onto 1000.
	r := parseDocLang(`<text><location value="100"/><location value="50"/><location value="300"/><location value="150"/>x</text>`, docLangOptions{})
	if len(r.blocks) != 1 || r.blocks[0].Box == nil || *r.blocks[0].Box != (Box{200, 100, 600, 300}) {
		t.Errorf("blocks = %+v", r.blocks)
	}
}

func TestDocLangV2TablePage(t *testing.T) {
	for _, size := range docLangV2Sizes {
		r := parseDocLang(readV2Fixture(t, size+"-page-02-table"), docLangOptions{})
		var tables []Block
		for _, b := range r.blocks {
			if b.Type == BlockTable {
				tables = append(tables, b)
			}
		}
		if len(tables) != 1 {
			t.Fatalf("%s: %d tables", size, len(tables))
		}
		if !strings.HasPrefix(tables[0].Text, "<ched>Region<ched>Q1<ched>Q2<ched>Q3<nl><fcel>North<fcel>120") {
			t.Errorf("%s: table text = %q", size, tables[0].Text)
		}
		var rows [][]string
		for _, line := range strings.Split(r.markdown, "\n") {
			if strings.HasPrefix(line, "|") && !strings.HasPrefix(line, "| ---") {
				cells := strings.Split(strings.Trim(line, "| "), " | ")
				rows = append(rows, cells)
			}
		}
		// A header row, then four data rows, each four columns wide.
		if len(rows) != 5 {
			t.Fatalf("%s: %d table rows: %v", size, len(rows), rows)
		}
		if want := []string{"Region", "Q1", "Q2", "Q3"}; !reflect.DeepEqual(rows[0], want) {
			t.Errorf("%s: header = %v", size, rows[0])
		}
		for i, row := range rows {
			if len(row) != 4 {
				t.Errorf("%s: row %d has %d columns: %v", size, i, len(row), row)
			}
		}
		if want := []string{"West", "143", "150", "158"}; !reflect.DeepEqual(rows[4], want) {
			t.Errorf("%s: last row = %v", size, rows[4])
		}
	}
}

func TestDocLangV2ListsKeepTheirMarkers(t *testing.T) {
	// The 2B model puts the number in <marker>; the 500M model leaves the
	// <ldiv> empty and writes it into the text. Both read as one ordered list.
	for _, size := range docLangV2Sizes {
		r := parseDocLang(readV2Fixture(t, size+"-page-03-checklist"), docLangOptions{})
		var lists []Block
		for _, b := range r.blocks {
			if strings.HasPrefix(b.Text, "1. ") {
				lists = append(lists, b)
			}
		}
		if len(lists) != 1 {
			t.Fatalf("%s: %d numbered lists in %+v", size, len(lists), r.blocks)
		}
		want := "1. Unpack the unit and check the parts\n2. Connect the power cable\n3. Attach the network cable\n" +
			"4. Press and hold the start button\n5. Wait for the green light\n6. Run the self test"
		if lists[0].Text != want {
			t.Errorf("%s: list = %q", size, lists[0].Text)
		}
		if lists[0].Box == nil || lists[0].Box.X0 != 100 || lists[0].Box.Y0 != 158 {
			t.Errorf("%s: list box = %+v, want the union of the six items starting at 100,158", size, lists[0].Box)
		}
	}
	// Bullets: a "-" marker and a "- " in the text both give one bullet.
	for _, size := range docLangV2Sizes {
		r := parseDocLang(readV2Fixture(t, size+"-page-01-memo"), docLangOptions{})
		if !strings.Contains(r.markdown, "- Extend the trial to a third site\n- Review the handover checklist\n- Report back in March") {
			t.Errorf("%s: markdown = %q", size, r.markdown)
		}
	}
	r := parseDocLang(readV2Fixture(t, "500m-granite-docling-sample-page"), docLangOptions{})
	if !strings.Contains(r.markdown, "- Alpha release shipped\n- Beta release planned") || strings.Contains(r.markdown, "- - ") {
		t.Errorf("bullet in text: %q", r.markdown)
	}
}

func TestDocLangV2FurnitureStaysOutOfMarkdown(t *testing.T) {
	r := parseDocLang(readV2Fixture(t, "2b-page-02-table"), docLangOptions{})
	if len(r.blocks) < 2 || r.blocks[0].Type != BlockOther || r.blocks[0].Text != "QUARTERLY RESULTS" ||
		r.blocks[len(r.blocks)-1].Type != BlockOther || r.blocks[len(r.blocks)-1].Text != "Page 2" {
		t.Fatalf("furniture blocks: %+v", r.blocks)
	}
	if strings.Contains(r.markdown, "QUARTERLY RESULTS") || strings.Contains(r.markdown, "Page 2") {
		t.Errorf("furniture leaked into Markdown: %q", r.markdown)
	}
	// A layer of furniture on an ordinary element does the same.
	r = parseDocLang(`<text><layer value="furniture"/><location value="1"/><location value="2"/><location value="3"/><location value="4"/>Draft</text><text>Body</text>`, docLangOptions{})
	if r.markdown != "Body" || len(r.blocks) != 2 || r.blocks[0].Type != BlockOther || r.blocks[0].Box == nil {
		t.Errorf("layer furniture: md=%q blocks=%+v", r.markdown, r.blocks)
	}
	// Any other layer value is just text.
	r = parseDocLang(`<text><layer value="body"/>Hi</text>`, docLangOptions{})
	if r.markdown != "Hi" || r.unknownTags {
		t.Errorf("body layer: %q unknown=%v", r.markdown, r.unknownTags)
	}
}

func TestDocLangV2Headings(t *testing.T) {
	in := `<heading level="1">a</heading><heading level="2">b</heading><heading level="5">c</heading>` +
		`<heading level="9">d</heading><heading>e</heading><heading level="x">f</heading><heading level="0">g</heading>`
	r := parseDocLang(in, docLangOptions{})
	want := "## a\n\n### b\n\n###### c\n\n###### d\n\n## e\n\n## f\n\n## g"
	if r.markdown != want || len(r.reasons()) != 0 {
		t.Errorf("markdown = %q (reasons %v)", r.markdown, r.reasons())
	}
	// A level written with single quotes or spaces still reads.
	if r := parseDocLang(`<heading  level = '3' >t</heading>`, docLangOptions{}); r.markdown != "#### t" {
		t.Errorf("single-quoted level: %q", r.markdown)
	}
}

// Unreadable location tokens degrade the page and never panic, in every
// element kind that takes them, including list items.
func TestDocLangV2MalformedLocationsDegrade(t *testing.T) {
	loc := func(v string) string { return `<location value="` + v + `"/>` }
	four := loc("10") + loc("20") + loc("30") + loc("40")
	cases := []struct {
		name string
		locs string
		box  *Box // nil: no box
		bad  bool
	}{
		{"four good", four, &Box{20, 40, 60, 80}, false},
		{"none", "", nil, false},
		{"three", loc("1") + loc("2") + loc("3"), nil, true},
		{"five", four + loc("5"), nil, true},
		{"missing value attribute", loc("1") + loc("2") + loc("3") + `<location/>`, nil, true},
		{"other attribute", loc("1") + loc("2") + loc("3") + `<location val="4"/>`, nil, true},
		{"empty value", loc("1") + loc("2") + loc("3") + loc(""), nil, true},
		{"non-numeric", loc("1") + loc("2") + loc("3") + loc("abc"), nil, true},
		{"fractional", loc("1") + loc("2") + loc("3") + loc("4.5"), nil, true},
		{"huge", loc("1") + loc("2") + loc("3") + loc("99999999999999999999999"), nil, true},
		{"huge digits", loc("1") + loc("2") + loc("3") + loc(strings.Repeat("9", 200)), nil, true},
		{"negative clamps", loc("-5") + loc("20") + loc("30") + loc("40"), &Box{0, 40, 60, 80}, true},
		{"past the grid clamps", loc("10") + loc("20") + loc("30") + loc("9999"), &Box{20, 40, 60, 1000}, true},
		{"unquoted value", `<location value=10/>` + loc("20") + loc("30") + loc("40"), &Box{20, 40, 60, 80}, false},
		{"unterminated quote", `<location value="10/>` + loc("20") + loc("30") + loc("40"), nil, true},
	}
	wraps := []struct {
		kind string
		wrap func(locs string) string
	}{
		{"text", func(l string) string { return "<text>" + l + "x</text>" }},
		{"heading", func(l string) string { return `<heading level="2">` + l + "x</heading>" }},
		{"table", func(l string) string { return "<table>" + l + "<fcel>a<nl></table>" }},
		{"list item", func(l string) string { return "<list><ldiv/>" + l + "x</list>" }},
		{"second list item", func(l string) string { return "<list><ldiv/>" + four + "a<ldiv/>" + l + "b</list>" }},
	}
	for _, wr := range wraps {
		for _, c := range cases {
			t.Run(wr.kind+"/"+c.name, func(t *testing.T) {
				r := parseDocLang(wr.wrap(c.locs), docLangOptions{})
				if len(r.blocks) == 0 {
					t.Fatalf("no blocks")
				}
				if r.badGeometry != c.bad {
					t.Errorf("badGeometry = %v, want %v", r.badGeometry, c.bad)
				}
				if hasReason(r, ReasonUnknownTags) {
					t.Errorf("location flagged as unknown tag")
				}
				b := r.blocks[0]
				switch wr.kind {
				case "second list item":
					// The first item's box survives; the bad one is left out.
					if b.Box == nil {
						t.Errorf("box lost")
					}
					return
				}
				switch {
				case c.box == nil && b.Box != nil:
					t.Errorf("box = %+v, want none", *b.Box)
				case c.box != nil && (b.Box == nil || *b.Box != *c.box):
					t.Errorf("box = %v, want %+v", b.Box, *c.box)
				}
				if c.box == nil && c.bad == false && r.sawGeometry {
					t.Errorf("geometry seen without locations")
				}
			})
		}
	}
	// A close tag for a location is stray markup, not a location.
	if r := parseDocLang(`<text>a</location></text>`, docLangOptions{}); !r.malformed {
		t.Error("stray </location> not reported")
	}
}

// Locations belong to the item before them; locations ahead of the first item
// belong to the list.
func TestDocLangV2ListLocationOwnership(t *testing.T) {
	loc := func(a, b, c, d int) string {
		return fmt.Sprintf(`<location value="%d"/><location value="%d"/><location value="%d"/><location value="%d"/>`, a, b, c, d)
	}
	r := parseDocLang(`<list>`+loc(0, 0, 250, 250)+`<ldiv/>`+loc(10, 10, 20, 20)+`a<ldiv/>`+loc(30, 30, 40, 40)+`b</list>`, docLangOptions{})
	if len(r.blocks) != 1 || r.blocks[0].Box == nil || *r.blocks[0].Box != (Box{0, 0, 500, 500}) || r.badGeometry {
		t.Errorf("list's own box should win: %+v bad=%v", r.blocks, r.badGeometry)
	}
	r = parseDocLang(`<list><ldiv/>`+loc(10, 10, 20, 20)+`a<ldiv/>`+loc(30, 30, 40, 40)+`b</list>`, docLangOptions{})
	if len(r.blocks) != 1 || r.blocks[0].Box == nil || *r.blocks[0].Box != (Box{20, 20, 80, 80}) || r.badGeometry {
		t.Errorf("union of items: %+v bad=%v", r.blocks, r.badGeometry)
	}
	// Item text may carry inline markup, and entities are decoded.
	r = parseDocLang(`<list class="ordered"><ldiv><marker>7)</marker></ldiv>`+loc(1, 1, 2, 2)+`x <bold>y</bold> &amp; z</list>`, docLangOptions{})
	if r.markdown != "7. x y & z" || len(r.reasons()) != 0 {
		t.Errorf("markdown = %q reasons %v", r.markdown, r.reasons())
	}
	// An ordered list whose marker is not a number numbers its items; an
	// unordered one with a bullet marker stays a bullet.
	r = parseDocLang(`<list class="ordered"><ldiv><marker>a.</marker></ldiv>x<ldiv><marker>b.</marker></ldiv>y</list>`, docLangOptions{})
	if r.markdown != "1. x\n2. y" {
		t.Errorf("lettered = %q", r.markdown)
	}
	r = parseDocLang("<list><ldiv><marker>•</marker></ldiv>x</list>", docLangOptions{})
	if r.markdown != "- x" {
		t.Errorf("bullet = %q", r.markdown)
	}
	// An empty item is skipped, and an unknown tag inside an ldiv is noted.
	r = parseDocLang(`<list><ldiv/>`+loc(1, 1, 2, 2)+`<ldiv><weird/></ldiv>kept</list>`, docLangOptions{})
	if r.markdown != "- kept" || !r.unknownTags {
		t.Errorf("empty item: %q unknown=%v", r.markdown, r.unknownTags)
	}
}

// The DocTags dialect still reads (the parser's older tests cover its forms in
// depth; this pins that the V2 changes did not move it).
func TestDocLangV2AndDocTagsShareOneWalker(t *testing.T) {
	v1 := parseDocLang(`<title><loc_50><loc_30><loc_450><loc_60>T</title><text><loc_1><loc_2><loc_3><loc_4>x</text>`, docLangOptions{})
	v2 := parseDocLang(`<title><location value="50"/><location value="30"/><location value="450"/><location value="60"/>T</title>`+
		`<text><location value="1"/><location value="2"/><location value="3"/><location value="4"/>x</text>`, docLangOptions{})
	if !reflect.DeepEqual(v1.blocks, v2.blocks) || v1.markdown != v2.markdown {
		t.Errorf("dialects disagree:\n%+v\n%+v", v1, v2)
	}
}

// The real replies through the whole adapter: not degraded, geometry on every
// block, nothing but Markdown in the Markdown.
func TestGraniteParsesRealDocLangV2Replies(t *testing.T) {
	for _, name := range docLangV2Names() {
		t.Run(name, func(t *testing.T) {
			f := newFakeEngine(t, readV2Fixture(t, name), "stop")
			resp := parseGranite(t, newGranite(t, f), pngBytes(t, 40, 30), ContentTypePNG)
			if resp.Degraded || len(resp.DegradedReasons) != 0 {
				t.Errorf("degraded: %v", resp.DegradedReasons)
			}
			if resp.Format != engine.OutputDocLang || len(resp.Blocks) == 0 {
				t.Fatalf("format=%s blocks=%d", resp.Format, len(resp.Blocks))
			}
			for _, b := range resp.Blocks {
				if b.Box == nil {
					t.Errorf("block without box: %+v", b)
				}
			}
			if strings.ContainsAny(resp.Markdown, "<>") {
				t.Errorf("markup leaked into Markdown: %q", resp.Markdown)
			}
		})
	}
}

// V2 forms are bounded work like the rest.
func TestDocLangV2HostileInputIsBounded(t *testing.T) {
	cases := map[string]string{
		"location flood":         "<text>" + strings.Repeat(`<location value="1"/>`, 200_000) + "x</text>",
		"location flood in list": "<list>" + strings.Repeat(`<location value="1"/>`, 200_000) + "<ldiv/>x</list>",
		"ldiv flood":             "<list>" + strings.Repeat("<ldiv/>a", 300_000) + "</list>",
		"marker flood":           "<list>" + strings.Repeat("<ldiv><marker>1.</marker></ldiv>a", 100_000) + "</list>",
		"locations between ldiv": "<list>" + strings.Repeat(`<ldiv/><location value="1"/>a`, 150_000) + "</list>",
		"deep lists":             strings.Repeat("<list><ldiv/>x", 50_000),
		"huge attribute":         `<heading level="` + strings.Repeat("9", 3_000_000) + `">x</heading>`,
		"huge value":             `<text><location value="` + strings.Repeat("9", 3_000_000) + `"/>x</text>`,
		"attribute soup":         "<list " + strings.Repeat("class=", 100_000) + ">x</list>",
		"layer flood":            "<text>" + strings.Repeat(`<layer value="furniture"/>`, 100_000) + "x</text>",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if len(in) > MaxOutputBytes {
				in = in[:MaxOutputBytes]
			}
			start := time.Now()
			r := parseDocLang(in, docLangOptions{})
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %v", d)
			}
			if len(r.blocks) > MaxBlocks+1 {
				t.Errorf("%d blocks escape the cap", len(r.blocks))
			}
		})
	}
	// Locations inside a list count against the node cap.
	in := "<list>" + strings.Repeat(`<location value="1"/>`, 400_000)
	if len(in) > MaxOutputBytes {
		in = in[:MaxOutputBytes]
	}
	tree := buildDocLangTree(in, false)
	if !tree.malformed {
		t.Error("list location flood must hit the node cap")
	}
	if got := countNodes(tree.root); got > maxDocLangNodes+2 {
		t.Errorf("tree has %d nodes", got)
	}
}

func TestDocLangAttrValue(t *testing.T) {
	cases := []struct {
		attrs, key, want string
		ok               bool
	}{
		{` value="12"`, "value", "12", true},
		{` value='12'`, "value", "12", true},
		{` value=12`, "value", "12", true},
		{` VALUE = "12" `, "value", "12", true},
		{` class="ordered" value="3"`, "value", "3", true},
		{` data-value="1" value="2"`, "value", "2", true},
		{` data-value="1"`, "value", "", false},
		{` value`, "value", "", false},
		{` value=`, "value", "", false},
		{` value="1`, "value", "", false},
		{``, "value", "", false},
		{` level="2"/`, "level", "2", true},
		{` level=2/`, "level", "2", true},
	}
	for _, c := range cases {
		got, ok := attrValue(c.attrs, c.key)
		if got != c.want || ok != c.ok {
			t.Errorf("attrValue(%q, %q) = %q %v, want %q %v", c.attrs, c.key, got, ok, c.want, c.ok)
		}
	}
}

// The smoke script's DocLang check reads the raw JSON response, where quotes in
// the content are escaped. It must accept the V2 <location value="N"/> form
// (and the older <loc_N>), and refuse a reply that is not DocLang.
func TestSmokeScriptRecognizesDocLangReplies(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	run := func(content string) error {
		// The engine writes < and > unescaped, so the test must too.
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}}}); err != nil {
			t.Fatal(err)
		}
		body := buf.Bytes()
		resp := filepath.Join(t.TempDir(), "response.json")
		if err := os.WriteFile(resp, body, 0o600); err != nil {
			t.Fatal(err)
		}
		script := `set -euo pipefail
export GRANITE_DOCLING_SMOKE_SOURCE_ONLY=1
. "$1"
check_doclang_reply "$2"
`
		out, err := exec.Command(bash, "-c", script, "bash", "../../scripts/granite-docling-smoke.sh", resp).CombinedOutput()
		if err != nil {
			t.Logf("script said: %s", out)
		}
		return err
	}
	for _, name := range docLangV2Names() {
		if err := run(readV2Fixture(t, name)); err != nil {
			t.Errorf("real reply %s refused: %v", name, err)
		}
	}
	if err := run(`<doclang><title><loc_50><loc_30><loc_450><loc_60>T</title></doclang>`); err != nil {
		t.Errorf("DocTags reply refused: %v", err)
	}
	for name, content := range map[string]string{
		"plain text":            "Just some words, no markup.",
		"tags without location": "<doclang><text>hello</text></doclang>",
		"location but no tags":  `<location value="1"/><location value="2"/>`,
		"stripped special":      "QUARTERLY NOTE Overview Revenue grew",
	} {
		if err := run(content); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
