package docparse

import (
	"html"
	"strconv"
	"strings"
)

// This file converts Granite Docling's DocLang output into the contract's
// Markdown and blocks, in Go, with no external dependency.
//
// DocLang is XML-like tag markup: a tag per layout element, location tokens
// giving the element's box, and, for tables, an OTSL cell grammar.
//
// Two dialects are read. The one the engine actually emits (Granite Docling V2,
// checked against replies from both model sizes, see testdata/doclang-v2) is
// "DocLang V2": a location is <location value="N"/>, four per element in the
// order x1, y1, x2, y2 on a 500 grid; page furniture carries
// <layer value="furniture"/>; a heading is <heading level="N">; a list is
// <list> or <list class="ordered"> whose items are an <ldiv> (holding the
// item's <marker>, or empty), then the item's four locations, then its text;
// tables use the OTSL cell tokens. The older DocTags dialect from the public
// Docling descriptions (<loc_N>, section_header_level_N, list_item) is kept
// because it costs nothing: both reach the same walker. What the parser does
// not know it degrades honestly rather than guessing (see Reason* in
// contract.go).
//
// The parser is a bounded tokenizer and a depth-limited tree builder. It never
// recurses deeper than maxDocLangDepth, never builds more than
// maxDocLangNodes nodes, stops after MaxBlocks+1 blocks, and treats every
// malformed input as data: stray or unclosed tags set a degraded reason, they
// do not panic.

// Bounds of the DocLang parser.
const (
	// maxDocLangDepth caps element nesting. A deeper open tag is dropped (its
	// text stays) and the page is degraded as malformed.
	maxDocLangDepth = 32
	// maxDocLangNodes caps the nodes of one page's tree. Past it the rest of
	// the input is ignored and the page is degraded as malformed.
	maxDocLangNodes = 200_000
	// maxPaddedTableCells caps rows*columns when a table is padded to a
	// rectangle; a larger table keeps its ragged rows.
	maxPaddedTableCells = 200_000
	// maxTagNameLen and maxTagAttrLen bound what counts as one tag.
	maxTagNameLen = 64
	maxTagAttrLen = 256
	// DefaultDocLangResolution is the side of the square grid <loc_N> values
	// are expressed on (docling's DocTags default), used when a config gives
	// none.
	DefaultDocLangResolution = 500
)

// dlNode is one node of the parsed tree: a text run (name == "") or an element.
type dlNode struct {
	name     string
	text     string
	attrs    string // raw attribute text of an element, at most maxTagAttrLen bytes
	locs     []int
	locBad   bool // a location value was unreadable (overflowed, missing or not a number)
	children []*dlNode
}

// dlLocNode is the name of a location token kept in order among a list's
// children (see buildDocLangTree): a V2 list holds its items' locations
// between the items, so they cannot be collapsed onto the list.
const dlLocNode = "#loc"

// Tag classes. A name in none of these is unknown.
var (
	// dlVoid tags carry no content of their own; text after them belongs to
	// the surrounding element (OTSL cells, line breaks).
	dlVoid = setOf("fcel", "ecel", "lcel", "ucel", "xcel", "ched", "rhed", "srow", "nl", "br")
	// dlContainers are transparent wrappers around a page's elements.
	dlContainers = setOf("doclang", "doctag", "doctags", "page", "document", "body")
	// dlInline tags may appear inside text and are dropped, keeping their text.
	dlInline = setOf("b", "bold", "i", "italic", "u", "underline", "strikethrough", "s", "strike",
		"sub", "subscript", "sup", "superscript", "inline", "hyperlink", "a", "span", "em", "strong")
	dlTextLike  = setOf("text", "paragraph", "caption", "footnote", "reference", "handwritten_text")
	dlFurniture = setOf("page_header", "page_footer")
	dlLists     = setOf("unordered_list", "ordered_list", "list")
	dlOther     = setOf("title", "formula", "equation", "code", "picture", "figure", "chart",
		"table", "otsl", "list_item", "section_header", "heading", "ldiv", "marker", "layer", dlLocNode)
)

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

func isSectionHeaderLevel(name string) (int, bool) {
	const p = "section_header_level_"
	if !strings.HasPrefix(name, p) {
		return 0, false
	}
	n, err := strconv.Atoi(name[len(p):])
	if err != nil || n < 1 {
		return 1, true
	}
	return n, true
}

// dlKnown reports whether name is a tag this parser understands anywhere.
func dlKnown(name string) bool {
	if _, ok := isSectionHeaderLevel(name); ok {
		return true
	}
	return dlVoid[name] || dlContainers[name] || dlInline[name] || dlTextLike[name] ||
		dlFurniture[name] || dlLists[name] || dlOther[name]
}

// dlTokens are the model's end-of-turn markers that survive decoding with
// special tokens kept; they are not markup.
var dlStripTokens = strings.NewReplacer("<end_of_utterance>", "", "<fake_token_around_image>", "")

// scanTag reads one tag at s[0] == '<'. ok is false when s does not start a
// well-formed tag (the '<' is then plain text).
func scanTag(s string) (name string, closing, selfClose bool, n int, ok bool) {
	name, closing, selfClose, _, n, ok = scanTagAttrs(s)
	return
}

// scanTagAttrs is scanTag that also returns the raw attribute text.
func scanTagAttrs(s string) (name string, closing, selfClose bool, attrs string, n int, ok bool) {
	i := 1
	if i < len(s) && s[i] == '/' {
		closing = true
		i++
	}
	start := i
	for i < len(s) && i-start <= maxTagNameLen {
		c := s[i]
		isAlpha := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isTail := isAlpha || (c >= '0' && c <= '9') || c == '-' || c == '.'
		if i == start && !isAlpha {
			return "", false, false, "", 0, false
		}
		if !isTail {
			break
		}
		i++
	}
	if i == start || i-start > maxTagNameLen {
		return "", false, false, "", 0, false
	}
	name = strings.ToLower(s[start:i])
	attrStart := i
	for i < len(s) && s[i] != '>' && s[i] != '<' && i-attrStart <= maxTagAttrLen {
		i++
	}
	if i >= len(s) || s[i] != '>' {
		return "", false, false, "", 0, false
	}
	if i > attrStart && s[i-1] == '/' {
		selfClose = true
	}
	if closing && i > attrStart && strings.TrimSpace(strings.TrimSuffix(s[attrStart:i], "/")) != "" {
		return "", false, false, "", 0, false
	}
	return name, closing, selfClose, s[attrStart:i], i + 1, true
}

// locDigits reports whether name is a <loc_N> token and returns N's digits.
func locDigits(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, "loc_")
	if !ok || rest == "" {
		return "", false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return "", false
		}
	}
	return rest, true
}

// attrValue returns the value of attribute key in raw attribute text: key="v",
// key='v' or an unquoted key=v. The key match is case-insensitive and only
// whole names match. ok is false when the attribute is absent or unterminated.
func attrValue(attrs, key string) (string, bool) {
	low := strings.ToLower(attrs)
	from := 0
	for from < len(low) {
		k := strings.Index(low[from:], key)
		if k < 0 {
			return "", false
		}
		k += from
		from = k + len(key)
		if k > 0 && !isAttrSep(low[k-1]) {
			continue
		}
		j := from
		for j < len(attrs) && (attrs[j] == ' ' || attrs[j] == '\t') {
			j++
		}
		if j >= len(attrs) || attrs[j] != '=' {
			continue
		}
		j++
		for j < len(attrs) && (attrs[j] == ' ' || attrs[j] == '\t') {
			j++
		}
		if j >= len(attrs) {
			return "", false
		}
		if q := attrs[j]; q == '"' || q == '\'' {
			end := strings.IndexByte(attrs[j+1:], q)
			if end < 0 {
				return "", false
			}
			return attrs[j+1 : j+1+end], true
		}
		end := j
		for end < len(attrs) && !isAttrSep(attrs[end]) && attrs[end] != '/' {
			end++
		}
		return attrs[j:end], true
	}
	return "", false
}

func isAttrSep(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

type dlTree struct {
	root *dlNode
	// malformed: stray/unclosed tags, nesting past the bound, or the node cap.
	malformed bool
	// sawElement: at least one tag (not a location token) was present.
	sawElement bool
}

// buildDocLangTree tokenizes s into a bounded tree. truncated says the
// engine's output stopped at its token limit, in which case tags left open at
// the end are expected and not counted as malformed.
func buildDocLangTree(s string, truncated bool) dlTree {
	t := dlTree{root: &dlNode{name: "#root"}}
	stack := []*dlNode{t.root}
	skipped := map[string]int{} // opens dropped at the depth bound, by name
	nodes := 0
	top := func() *dlNode { return stack[len(stack)-1] }
	addText := func(txt string) bool {
		if txt == "" {
			return true
		}
		// Every run is its own node, so a flood of tokens between text runs
		// costs a node each (and hits the node cap), never a growing string
		// copy. Consumers join adjacent runs.
		if nodes++; nodes > maxDocLangNodes {
			return false
		}
		p := top()
		p.children = append(p.children, &dlNode{text: txt})
		return true
	}

	textStart, i := 0, 0
scan:
	for i < len(s) {
		if s[i] != '<' {
			next := strings.IndexByte(s[i:], '<')
			if next < 0 {
				i = len(s)
			} else {
				i += next
			}
			continue
		}
		name, closing, selfClose, attrs, n, ok := scanTagAttrs(s[i:])
		if !ok {
			i++ // a bare '<' is text
			continue
		}
		if !addText(s[textStart:i]) {
			t.malformed = true
			break scan
		}
		i += n
		textStart = i

		var (
			locVal int
			locOK  bool
			isLoc  bool
		)
		if digits, ok := locDigits(name); ok && !closing {
			// DocTags: <loc_N>.
			isLoc = true
			v, err := strconv.Atoi(digits)
			locVal, locOK = v, err == nil
		} else if name == "location" && !closing {
			// DocLang V2: <location value="N"/>. A missing, non-numeric or
			// overflowing value is a bad location, not a panic and not a zero.
			isLoc = true
			if raw, found := attrValue(attrs, "value"); found {
				v, err := strconv.Atoi(strings.TrimSpace(raw))
				locVal, locOK = v, err == nil
			}
		}
		if isLoc {
			p := top()
			if dlLists[p.name] {
				// A list keeps its locations in order among its items.
				if nodes++; nodes > maxDocLangNodes {
					t.malformed = true
					break scan
				}
				p.children = append(p.children, &dlNode{name: dlLocNode, locs: []int{locVal}, locBad: !locOK})
			} else if locOK {
				p.locs = append(p.locs, locVal)
			} else {
				p.locBad = true
			}
			continue
		}
		t.sawElement = true
		switch {
		case closing:
			if skipped[name] > 0 {
				skipped[name]--
				continue
			}
			found := -1
			for k := len(stack) - 1; k >= 1; k-- {
				if stack[k].name == name {
					found = k
					break
				}
			}
			if found < 0 {
				t.malformed = true // stray close tag
				continue
			}
			if found != len(stack)-1 {
				t.malformed = true // closed over still-open inner elements
			}
			stack = stack[:found]
		case dlVoid[name] || selfClose:
			if nodes++; nodes > maxDocLangNodes {
				t.malformed = true
				break scan
			}
			top().children = append(top().children, &dlNode{name: name, attrs: attrs})
		default:
			if len(stack) > maxDocLangDepth {
				skipped[name]++
				t.malformed = true
				continue
			}
			if nodes++; nodes > maxDocLangNodes {
				t.malformed = true
				break scan
			}
			el := &dlNode{name: name, attrs: attrs}
			top().children = append(top().children, el)
			stack = append(stack, el)
		}
	}
	if !t.malformed || i >= len(s) {
		addText(s[textStart:])
	}
	if len(stack) > 1 && !truncated {
		t.malformed = true // unclosed at end of input
	}
	return t
}

// docLangResult is parseDocLang's output.
type docLangResult struct {
	blocks   []Block
	markdown string

	unknownTags bool
	malformed   bool
	badGeometry bool
	sawGeometry bool
	// plainText: the output had no markup at all.
	plainText bool
	// overflow: more than MaxBlocks blocks; blocks holds MaxBlocks+1.
	overflow bool
}

// docLangOptions configures parseDocLang.
type docLangOptions struct {
	// Resolution is the <loc_N> grid side; 0 means DefaultDocLangResolution.
	Resolution int
	// Truncated says the engine hit its token limit.
	Truncated bool
}

// parseDocLang converts DocLang to blocks and Markdown. It never panics and
// does bounded work for any input.
func parseDocLang(content string, opt docLangOptions) docLangResult {
	content = strings.TrimSpace(stripSpecialTokens(dlStripTokens.Replace(content)))
	res := docLangResult{}
	if content == "" {
		return res
	}
	tree := buildDocLangTree(content, opt.Truncated)
	res.malformed = tree.malformed
	if !tree.sawElement {
		res.plainText = true
		res.blocks = coarseBlocks(content)
		if len(res.blocks) > MaxBlocks {
			res.blocks, res.overflow = res.blocks[:MaxBlocks+1], true
		}
		res.markdown = content
		return res
	}
	resolution := opt.Resolution
	if resolution <= 0 {
		resolution = DefaultDocLangResolution
	}
	w := &dlWalker{res: &res, resolution: resolution}
	w.blocks(tree.root.children, 0)
	res.markdown = strings.Join(w.md, "\n\n")
	return res
}

type dlWalker struct {
	res        *docLangResult
	resolution int
	md         []string
}

func (w *dlWalker) full() bool { return w.res.overflow }

// emit adds one block and its Markdown. Page furniture passes md == "".
func (w *dlWalker) emit(b Block, md string) {
	if w.res.overflow {
		return
	}
	if len(w.res.blocks) >= MaxBlocks {
		w.res.overflow = true
		w.res.blocks = append(w.res.blocks, b)
		return
	}
	if b.Box != nil {
		w.res.sawGeometry = true
	}
	w.res.blocks = append(w.res.blocks, b)
	if md != "" {
		w.md = append(w.md, md)
	}
}

// boxOf turns an element's own location tokens into a grid box. Zero tokens is
// no geometry; anything but four, or a value past the resolution, is bad
// geometry (past-resolution values are clamped, the rest dropped).
func (w *dlWalker) boxOf(n *dlNode) *Box { return w.boxFrom(n.locs, n.locBad) }

// boxFrom is boxOf over a location list.
func (w *dlWalker) boxFrom(locs []int, bad bool) *Box {
	if bad {
		w.res.badGeometry = true
		return nil
	}
	switch len(locs) {
	case 0:
		return nil
	case 4:
	default:
		w.res.badGeometry = true
		return nil
	}
	var g [4]int
	for i, v := range locs {
		if v < 0 || v > w.resolution {
			w.res.badGeometry = true
			if v < 0 {
				v = 0
			} else {
				v = w.resolution
			}
		}
		g[i] = int(int64(v) * GridSize / int64(w.resolution))
	}
	if g[0] > g[2] {
		g[0], g[2] = g[2], g[0]
	}
	if g[1] > g[3] {
		g[1], g[3] = g[3], g[1]
	}
	return &Box{X0: g[0], Y0: g[1], X1: g[2], Y1: g[3]}
}

// text flattens a subtree to text: inline tags and known block tags inside a
// text-like element lose their markup, <br> is a newline, and an unknown tag
// is noted and flattened too.
func (w *dlWalker) text(n *dlNode) string {
	var sb strings.Builder
	w.flatten(n, &sb)
	return strings.TrimSpace(sb.String())
}

func (w *dlWalker) flatten(n *dlNode, sb *strings.Builder) {
	for _, c := range n.children {
		switch {
		case c.name == "":
			sb.WriteString(html.UnescapeString(c.text))
		case c.name == "br":
			sb.WriteByte('\n')
		default:
			if !dlKnown(c.name) {
				w.res.unknownTags = true
			}
			w.flatten(c, sb)
		}
	}
}

// noteUnknown flags unknown tags in a subtree whose content is not used.
func (w *dlWalker) noteUnknown(n *dlNode) {
	for _, c := range n.children {
		if c.name == "" {
			continue
		}
		if !dlKnown(c.name) {
			w.res.unknownTags = true
		}
		w.noteUnknown(c)
	}
}

// blocks walks a sequence of block-level nodes.
func (w *dlWalker) blocks(nodes []*dlNode, depth int) {
	for i := 0; i < len(nodes) && !w.full(); i++ {
		n := nodes[i]
		switch {
		case n.name == "":
			// Adjacent text runs (a dropped tag or location token sat between
			// them) are one stray paragraph.
			var sb strings.Builder
			sb.WriteString(html.UnescapeString(n.text))
			for i+1 < len(nodes) && nodes[i+1].name == "" {
				i++
				sb.WriteString(html.UnescapeString(nodes[i].text))
			}
			if txt := strings.TrimSpace(sb.String()); txt != "" {
				w.emit(Block{Type: BlockText, Text: txt}, txt)
			}
		case dlContainers[n.name]:
			w.blocks(n.children, depth+1)
		case n.name == "list_item":
			// A run of bare items is one list.
			run := []*dlNode{n}
			for i+1 < len(nodes) && (nodes[i+1].name == "list_item" ||
				(nodes[i+1].name == "" && strings.TrimSpace(nodes[i+1].text) == "")) {
				i++
				if nodes[i].name == "list_item" {
					run = append(run, nodes[i])
				}
			}
			w.list(&dlNode{name: "unordered_list", children: run})
		default:
			w.element(n, depth)
		}
	}
}

func (w *dlWalker) element(n *dlNode, depth int) {
	name := n.name
	if lvl, ok := isSectionHeaderLevel(name); ok {
		w.heading(n, lvl+1)
		return
	}
	if layerOf(n) == "furniture" && (dlTextLike[name] || dlHeadingLike(name)) {
		// Furniture on a layer other than a page_header/page_footer tag: a
		// block of its own, kept out of the Markdown like them.
		if txt := w.text(n); txt != "" {
			w.emit(Block{Type: BlockOther, Box: w.boxOf(n), Text: txt}, "")
		} else {
			w.boxOf(n)
		}
		return
	}
	switch {
	case name == "title":
		w.heading(n, 1)
	case name == "heading":
		// DocLang V2 <heading level="N">: level N is the DocTags
		// section_header_level_N, so the same Markdown depth (a title is #).
		lvl := 1
		if raw, ok := attrValue(n.attrs, "level"); ok {
			if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 1 {
				lvl = v
			}
		}
		if lvl > 5 {
			lvl = 5
		}
		w.heading(n, lvl+1)
	case name == "section_header":
		w.heading(n, 2)
	case dlTextLike[name]:
		if txt := w.text(n); txt != "" {
			w.emit(Block{Type: BlockText, Box: w.boxOf(n), Text: txt}, txt)
		} else {
			w.boxOf(n) // still validate geometry
		}
	case dlFurniture[name]:
		if txt := w.text(n); txt != "" {
			w.emit(Block{Type: BlockOther, Box: w.boxOf(n), Text: txt}, "")
		}
	case name == "formula" || name == "equation":
		if txt := w.text(n); txt != "" {
			w.emit(Block{Type: BlockFormula, Box: w.boxOf(n), Text: txt}, "$$\n"+txt+"\n$$")
		}
	case name == "code":
		var sb strings.Builder
		w.flatten(n, &sb)
		code := strings.Trim(sb.String(), "\n")
		if strings.TrimSpace(code) != "" {
			fence := fenceFor(code)
			w.emit(Block{Type: BlockOther, Box: w.boxOf(n), Text: code}, fence+"\n"+code+"\n"+fence)
		}
	case name == "picture" || name == "figure" || name == "chart":
		w.picture(n)
	case name == "table" || name == "otsl":
		w.table(n)
	case dlLists[name]:
		w.list(n)
	default:
		// Unknown (or an inline/void tag at block level): its content is
		// processed in place, as if the tag were absent.
		if !dlKnown(name) {
			w.res.unknownTags = true
		}
		if depth < maxDocLangDepth {
			w.blocks(n.children, depth+1)
		}
	}
}

func dlHeadingLike(name string) bool {
	return name == "title" || name == "heading" || name == "section_header"
}

// layerOf returns the value of an element's own <layer value="..."/> child.
func layerOf(n *dlNode) string {
	for _, c := range n.children {
		if c.name == "layer" {
			v, _ := attrValue(c.attrs, "value")
			return strings.ToLower(strings.TrimSpace(v))
		}
	}
	return ""
}

func (w *dlWalker) heading(n *dlNode, level int) {
	txt := strings.Join(strings.Fields(w.text(n)), " ")
	if txt == "" {
		w.boxOf(n)
		return
	}
	if level > 6 {
		level = 6
	}
	w.emit(Block{Type: BlockTitle, Box: w.boxOf(n), Text: txt}, strings.Repeat("#", level)+" "+txt)
}

// fenceFor returns a backtick fence longer than any run inside code.
func fenceFor(code string) string {
	longest, run := 0, 0
	for i := 0; i < len(code); i++ {
		if code[i] == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	if longest < 3 {
		longest = 2
	}
	return strings.Repeat("`", longest+1)
}

func (w *dlWalker) picture(n *dlNode) {
	var caps []string
	for _, c := range n.children {
		if c.name == "caption" {
			if t := w.text(c); t != "" {
				caps = append(caps, t)
			}
			continue
		}
		if c.name != "" {
			w.noteUnknown(&dlNode{children: []*dlNode{c}})
			if !dlKnown(c.name) {
				w.res.unknownTags = true
			}
		}
	}
	caption := strings.Join(caps, " ")
	md := "[figure]"
	if caption != "" {
		md += " " + caption
	}
	w.emit(Block{Type: BlockFigure, Box: w.boxOf(n), Text: caption}, md)
}

// dlListItem is one list item being assembled.
type dlListItem struct {
	marker string
	sb     strings.Builder
	locs   []int
	locBad bool
	nested []*dlNode
	// fromLdiv: a DocLang V2 item (an <ldiv> opened it), whose text and
	// locations follow it as siblings rather than being children.
	fromLdiv bool
	node     *dlNode // the <list_item> of a DocTags item
}

// bulletMarkers are item markers that mean "unordered".
const bulletMarkers = "-*+\u2022\u25e6\u25aa\u00b7\u2013"

// numberedMarker reports whether m is a decimal item number such as "3." or
// "3)", returning the digits. At most 9 digits, so it always fits an int.
func numberedMarker(m string) (string, bool) {
	i := 0
	for i < len(m) && m[i] >= '0' && m[i] <= '9' {
		i++
	}
	if i == 0 || i > 9 || i != len(m)-1 || (m[i] != '.' && m[i] != ')') {
		return "", false
	}
	return m[:i], true
}

// splitLeadingMarker splits a marker the engine wrote into the item text ("- x",
// "3. x") when its <ldiv> was empty.
func splitLeadingMarker(text string) (marker, rest string) {
	sp := strings.IndexByte(text, ' ')
	if sp <= 0 {
		return "", text
	}
	head := text[:sp]
	if _, ok := numberedMarker(head); ok {
		return head, strings.TrimSpace(text[sp:])
	}
	if r := []rune(head); len(r) == 1 && strings.ContainsRune(bulletMarkers, r[0]) {
		return head, strings.TrimSpace(text[sp:])
	}
	return "", text
}

// list renders an ordered or unordered list (with nesting) as one block.
//
// DocTags items are <list_item> children. DocLang V2 items are flat: an <ldiv>
// (with the item's <marker>, or empty) opens an item, and that item's
// locations and text follow it up to the next <ldiv>. Locations before the
// first item belong to the list itself.
func (w *dlWalker) list(n *dlNode) {
	var lines []string
	var union *Box
	count := 0
	var topOwn []int // the list's own locations
	topOwnBad := false
	var walk func(l *dlNode, level int)
	walk = func(l *dlNode, level int) {
		ordered := l.name == "ordered_list"
		if v, ok := attrValue(l.attrs, "class"); ok && strings.Contains(strings.ToLower(v), "ordered") &&
			!strings.Contains(strings.ToLower(v), "unordered") {
			ordered = true
		}
		idx := 0
		var own []int // the list's own locations: those before its first item
		ownBad := false
		var cur *dlListItem
		finish := func() {
			it := cur
			cur = nil
			if it == nil {
				return
			}
			idx++
			count++
			text := strings.Join(strings.Fields(it.sb.String()), " ")
			marker := it.marker
			if marker == "" && it.fromLdiv {
				marker, text = splitLeadingMarker(text)
			}
			if b := w.boxFrom(it.locs, it.locBad); b != nil {
				union = unionBox(union, b)
			}
			prefix := "- "
			if digits, ok := numberedMarker(marker); ok {
				prefix = digits + ". "
			} else if ordered && !strings.ContainsAny(marker, bulletMarkers) {
				prefix = strconv.Itoa(idx) + ". "
			}
			if text != "" || it.node != nil {
				lines = append(lines, strings.Repeat("  ", level)+prefix+text)
			}
			for _, nl := range it.nested {
				walk(nl, level+1)
			}
		}
		for _, c := range l.children {
			if count > maxDocLangNodes || w.full() {
				return
			}
			switch {
			case c.name == dlLocNode:
				switch {
				case cur != nil && cur.fromLdiv:
					if c.locBad {
						cur.locBad = true
					} else {
						cur.locs = append(cur.locs, c.locs...)
					}
				case cur == nil && idx == 0:
					if c.locBad {
						ownBad = true
					} else {
						own = append(own, c.locs...)
					}
				}
			case c.name == "ldiv":
				finish()
				cur = &dlListItem{fromLdiv: true}
				for _, m := range c.children {
					switch {
					case m.name == "marker":
						cur.marker = strings.TrimSpace(w.text(m))
					case m.name == "":
					default:
						if !dlKnown(m.name) {
							w.res.unknownTags = true
						}
					}
				}
			case c.name == "list_item":
				finish()
				cur = &dlListItem{node: c, locs: c.locs, locBad: c.locBad}
				for _, ic := range c.children {
					switch {
					case ic.name == "":
						cur.sb.WriteString(html.UnescapeString(ic.text))
					case dlLists[ic.name]:
						cur.nested = append(cur.nested, ic)
					case ic.name == "br":
						cur.sb.WriteByte(' ')
					default:
						if !dlKnown(ic.name) {
							w.res.unknownTags = true
						}
						w.flatten(&dlNode{children: []*dlNode{ic}}, &cur.sb)
					}
				}
				finish()
			case dlLists[c.name]:
				if cur != nil && cur.fromLdiv {
					cur.nested = append(cur.nested, c)
				} else {
					walk(c, level+1)
				}
			case c.name == "":
				// Text after an <ldiv> is the item's; stray text between
				// DocTags items is ignored.
				if cur != nil && cur.fromLdiv {
					cur.sb.WriteString(html.UnescapeString(c.text))
				}
			case c.name == "br":
				if cur != nil && cur.fromLdiv {
					cur.sb.WriteByte(' ')
				}
			default:
				if !dlKnown(c.name) {
					w.res.unknownTags = true
				}
				if cur != nil && cur.fromLdiv {
					w.flatten(&dlNode{children: []*dlNode{c}}, &cur.sb)
				}
			}
		}
		finish()
		if level == 0 {
			topOwn, topOwnBad = own, ownBad
		}
	}
	walk(n, 0)
	if len(lines) == 0 {
		w.boxFrom(topOwn, topOwnBad)
		return
	}
	box := w.boxFrom(topOwn, topOwnBad)
	if box == nil {
		box = union
	}
	txt := strings.Join(lines, "\n")
	w.emit(Block{Type: BlockText, Box: box, Text: txt}, txt)
}

func unionBox(a, b *Box) *Box {
	if a == nil {
		cp := *b
		return &cp
	}
	if b.X0 < a.X0 {
		a.X0 = b.X0
	}
	if b.Y0 < a.Y0 {
		a.Y0 = b.Y0
	}
	if b.X1 > a.X1 {
		a.X1 = b.X1
	}
	if b.Y1 > a.Y1 {
		a.Y1 = b.Y1
	}
	return a
}

// table renders an OTSL table: Block.Text is the cell-token markup (the
// engine's own table markup, per the contract) and Markdown is a pipe table
// whose first row is the header.
func (w *dlWalker) table(n *dlNode) {
	var (
		rows    [][]string
		cur     []string
		pending strings.Builder
		inCell  bool
		otsl    strings.Builder
		caps    []string
		cells   int
	)
	commit := func() {
		if !inCell {
			return
		}
		cur = append(cur, strings.Join(strings.Fields(pending.String()), " "))
		pending.Reset()
		inCell = false
	}
	endRow := func() {
		commit()
		if cur != nil {
			rows = append(rows, cur)
			cur = nil
		}
	}
	var gather func(t *dlNode)
	gather = func(t *dlNode) {
		for _, c := range t.children {
			if cells > maxDocLangNodes {
				return
			}
			switch {
			case c.name == "":
				txt := html.UnescapeString(c.text)
				otsl.WriteString(txt)
				if inCell {
					pending.WriteString(txt)
				}
			case c.name == "layer":
				// Page-layer marker, not a cell.
			case c.name == "nl":
				otsl.WriteString("<nl>")
				endRow()
			case dlVoid[c.name] && c.name != "br":
				otsl.WriteString("<" + c.name + ">")
				commit()
				inCell = true
				cells++
				switch c.name {
				case "ecel", "lcel", "ucel", "xcel":
					// merged or empty: no text of its own
					commit()
				}
			case c.name == "caption":
				if txt := w.text(c); txt != "" {
					caps = append(caps, txt)
				}
			case c.name == "otsl" || c.name == "table":
				if len(n.locs) == 0 && len(c.locs) > 0 && c != n {
					n.locs, n.locBad = c.locs, n.locBad || c.locBad
				}
				gather(c)
			default:
				if !dlKnown(c.name) {
					w.res.unknownTags = true
				}
				var sb strings.Builder
				w.flatten(&dlNode{children: []*dlNode{c}}, &sb)
				if c.name == "br" {
					sb.WriteByte(' ')
				}
				otsl.WriteString(sb.String())
				if inCell {
					pending.WriteString(sb.String())
				}
			}
		}
	}
	gather(n)
	endRow()
	if len(rows) == 0 {
		w.boxOf(n)
		return
	}

	cols := len(rows[0])
	if cols > 0 && len(rows)*cols <= maxPaddedTableCells {
		for i, r := range rows {
			for len(r) < cols {
				r = append(r, "")
			}
			rows[i] = r[:cols]
		}
	}
	var md strings.Builder
	cell := func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(s, "|", `\|`), "\n", " ")
	}
	writeRow := func(r []string) {
		md.WriteString("|")
		for _, c := range r {
			md.WriteString(" " + cell(c) + " |")
		}
		md.WriteString("\n")
	}
	writeRow(rows[0])
	md.WriteString("|")
	for range rows[0] {
		md.WriteString(" --- |")
	}
	md.WriteString("\n")
	for _, r := range rows[1:] {
		writeRow(r)
	}
	table := strings.TrimRight(md.String(), "\n")
	if c := strings.Join(caps, " "); c != "" {
		table = c + "\n\n" + table
	}
	w.emit(Block{Type: BlockTable, Box: w.boxOf(n), Text: strings.TrimSpace(otsl.String())}, table)
}

// reasons lists the degraded reasons a parse result implies, in a stable order.
func (r docLangResult) reasons() []string {
	var out []string
	if r.unknownTags {
		out = append(out, ReasonUnknownTags)
	}
	if r.malformed {
		out = append(out, ReasonMalformedMarkup)
	}
	if r.badGeometry {
		out = append(out, ReasonBadGeometry)
	}
	return out
}
