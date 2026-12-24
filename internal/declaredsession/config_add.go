package declaredsession

import (
	"bytes"
	"io"

	"gopkg.in/yaml.v3"
)

// AddDeclaration appends one declaration to sessions.yaml and returns the
// declaration as the file now holds it. It is the only config write in this
// package: it never edits or removes an existing entry, it refuses a name that
// is already declared (ErrConflict), and it publishes only a whole file that
// DecodeConfig accepts, so the reconciler never sees a half-written or invalid
// file. entry is one YAML mapping in the sessions.yaml declaration shape; keys
// it omits take the usual defaults.
//
// The read and the replace are not one atomic step: a second writer of the same
// UID between them loses its edit. That UID is already inside the storage
// boundary (see Store), and the write is an explicit operator action.
func (s *Store) AddDeclaration(entry []byte) (Declaration, error) {
	node, err := declarationEntryNode(entry)
	if err != nil {
		return Declaration{}, err
	}
	raw, present, err := readPrivateAt(s.anchor, "sessions.yaml", MaxConfigBytes, s.uid)
	if err != nil {
		return Declaration{}, err
	}
	var doc yaml.Node
	if present {
		if _, err := DecodeConfig(raw); err != nil {
			// Never rewrite a file the operator has to fix by hand.
			return Declaration{}, err
		}
		if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
			return Declaration{}, ErrConfig
		}
	} else {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := doc.Content[0]
	var list *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "sessions" {
			list = root.Content[i+1]
		}
	}
	if list == nil {
		list = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "sessions"}, list)
	}
	list.Content = append(list.Content, node)
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if encoder.Encode(&doc) != nil || encoder.Close() != nil {
		return Declaration{}, ErrConfig
	}
	snapshot, err := DecodeConfig(out.Bytes())
	if err != nil {
		// A duplicate name, a bad value or a full file all land here.
		if present {
			if before, decErr := DecodeConfig(raw); decErr == nil {
				if _, exists := before.Lookup(entryName(node)); exists {
					return Declaration{}, ErrConflict
				}
			}
		}
		return Declaration{}, err
	}
	added, ok := snapshot.Lookup(entryName(node))
	if !ok {
		return Declaration{}, ErrConfig
	}
	if err := writePrivateAt(s.anchor, "sessions.yaml", out.Bytes(), MaxConfigBytes, s.uid); err != nil {
		return Declaration{}, err
	}
	return added, nil
}

func declarationEntryNode(entry []byte) (*yaml.Node, error) {
	if len(entry) == 0 || len(entry) > MaxConfigBytes {
		return nil, ErrConfig
	}
	decoder := yaml.NewDecoder(bytes.NewReader(entry))
	var doc yaml.Node
	if decoder.Decode(&doc) != nil || len(doc.Content) != 1 || decoder.Decode(new(yaml.Node)) != io.EOF {
		return nil, ErrConfig
	}
	node := doc.Content[0]
	if !declarationNode(node) || entryName(node) == "" {
		return nil, ErrConfig
	}
	return node, nil
}

func entryName(node *yaml.Node) string {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == "name" {
			return node.Content[i+1].Value
		}
	}
	return ""
}
