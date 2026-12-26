package appdrive

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Bounds on a page source. A real app screen is far below them.
const (
	MaxSourceBytes = 32 << 20
	MaxSourceNodes = 20000
	MaxSourceDepth = 256
)

// Frame is an element's rectangle in screen points.
type Frame struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// Node is one normalized accessibility element.
type Node struct {
	// Ref names the element for Tap and Type: "id:<identifier>" when the
	// identifier is unique in this snapshot, otherwise "xpath:<path>".
	Ref     string   `json:"ref"`
	Role    string   `json:"role"`
	ID      string   `json:"id,omitempty"`
	Label   string   `json:"label,omitempty"`
	Value   string   `json:"value,omitempty"`
	Frame   Frame    `json:"frame"`
	Enabled bool     `json:"enabled"`
	Traits  []string `json:"traits,omitempty"`
	// Secure marks a secure text field; its value is never reported.
	Secure   bool    `json:"secure,omitempty"`
	Children []*Node `json:"children,omitempty"`
}

const xcuiPrefix = "XCUIElementType"

func isSecureType(t string) bool {
	return strings.TrimPrefix(t, xcuiPrefix) == "SecureTextField"
}

// ParseIOSSource normalizes an XCUITest page source. The root is the
// document's first element under the AppiumAUT wrapper (the application).
func ParseIOSSource(src []byte) (*Node, error) {
	if len(src) > MaxSourceBytes {
		return nil, fmt.Errorf("appdrive: source over %d bytes", MaxSourceBytes)
	}
	dec := xml.NewDecoder(bytes.NewReader(src))
	dec.Strict = true
	type frame struct {
		node  *Node
		path  string
		count int // children seen so far
	}
	var (
		stack []*frame
		root  *Node
		nodes int
		all   []*Node
	)
	// The document element gets path "/*"; each child "/*[n]".
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("appdrive: parse source: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(stack) >= MaxSourceDepth {
				return nil, fmt.Errorf("appdrive: source deeper than %d", MaxSourceDepth)
			}
			nodes++
			if nodes > MaxSourceNodes {
				return nil, fmt.Errorf("appdrive: source has more than %d elements", MaxSourceNodes)
			}
			var path string
			if len(stack) == 0 {
				if root != nil {
					return nil, errors.New("appdrive: source has more than one root")
				}
				path = "/*"
			} else {
				parent := stack[len(stack)-1]
				parent.count++
				path = parent.path + "/*[" + strconv.Itoa(parent.count) + "]"
			}
			n := nodeFromElement(t)
			n.Ref = "xpath:" + path
			if len(stack) == 0 {
				root = n
			} else {
				p := stack[len(stack)-1].node
				p.Children = append(p.Children, n)
			}
			all = append(all, n)
			stack = append(stack, &frame{node: n, path: path})
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, errors.New("appdrive: unbalanced source")
			}
			stack = stack[:len(stack)-1]
		}
	}
	if root == nil {
		return nil, errors.New("appdrive: empty source")
	}
	// Prefer the accessibility identifier when it names exactly one element.
	seen := map[string]int{}
	for _, n := range all {
		if n.ID != "" {
			seen[n.ID]++
		}
	}
	for _, n := range all {
		if n.ID != "" && seen[n.ID] == 1 {
			n.Ref = "id:" + n.ID
		}
	}
	// AppiumAUT wraps the application; report the application itself.
	if root.Role == "AppiumAUT" && len(root.Children) == 1 {
		return root.Children[0], nil
	}
	return root, nil
}

func nodeFromElement(e xml.StartElement) *Node {
	attr := map[string]string{}
	for _, a := range e.Attr {
		attr[a.Name.Local] = a.Value
	}
	typ := attr["type"]
	if typ == "" {
		typ = e.Name.Local
	}
	n := &Node{
		Role:    strings.TrimPrefix(typ, xcuiPrefix),
		ID:      attr["name"],
		Label:   attr["label"],
		Value:   attr["value"],
		Enabled: attr["enabled"] != "false",
		Frame: Frame{
			X:      num(attr["x"]),
			Y:      num(attr["y"]),
			Width:  num(attr["width"]),
			Height: num(attr["height"]),
		},
	}
	if tr := attr["traits"]; tr != "" {
		for _, s := range strings.Split(tr, ",") {
			if s = strings.TrimSpace(s); s != "" {
				n.Traits = append(n.Traits, s)
			}
		}
	}
	if isSecureType(typ) {
		n.Secure = true
		n.Value = ""
	}
	return n
}

func num(s string) float64 {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return f
}

// ParseRef splits a ref into a WebDriver locator strategy and value.
func ParseRef(ref string) (using, value string, err error) {
	switch {
	case strings.HasPrefix(ref, "id:") && len(ref) > 3:
		return "accessibility id", ref[3:], nil
	case strings.HasPrefix(ref, "xpath:") && len(ref) > 6:
		return "xpath", ref[6:], nil
	}
	return "", "", fmt.Errorf("appdrive: element ref must be id:<identifier> or xpath:<path>, got %q", ref)
}
