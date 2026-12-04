package localmodels

import (
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"path"
	"sort"
	"strings"
)

// HFModelRef is an unambiguous model repository. Metadata resolution pins
// Revision to a commit before any file transfer begins.
type HFModelRef struct {
	Repo     string
	Revision string
}

// ParseHFModelRef accepts a model repository URL or an org/repo identifier.
// File URLs and other hosts are refused rather than guessed into a repo.
func ParseHFModelRef(input string) (HFModelRef, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return HFModelRef{}, fmt.Errorf("model repository is required")
	}
	if strings.Contains(input, "://") {
		u, err := url.Parse(input)
		if err != nil || u.Scheme != "https" || u.Host != "huggingface.co" ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return HFModelRef{}, fmt.Errorf("model link must be a Hugging Face repository URL")
		}
		input = strings.Trim(u.Path, "/")
	}
	parts := strings.Split(input, "/")
	if len(parts) != 2 || !safeHFSegment(parts[0]) || !safeHFSegment(parts[1]) {
		return HFModelRef{}, fmt.Errorf("model link must identify one org/repository")
	}
	return HFModelRef{Repo: strings.Join(parts, "/"), Revision: "main"}, nil
}

func safeHFSegment(value string) bool {
	if value == "" || value == "." || value == ".." || len(value) > 96 {
		return false
	}
	for _, c := range value {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// HFFile is one file resolved at a pinned repository commit.
type HFFile struct {
	Path   string
	Size   int64
	SHA256 string
}

// SelectGGUFFiles includes every shard of the requested quantization and a
// unique projector when present. Ambiguous or unverified trees fail closed.
func SelectGGUFFiles(entries []HFFile, quant string) ([]HFFile, error) {
	quant = strings.ToUpper(strings.TrimSpace(quant))
	if !safeHFSegment(quant) || len(quant) > 48 {
		return nil, fmt.Errorf("invalid GGUF quantization")
	}
	var selected, projectors []HFFile
	var total int64
	for _, entry := range entries {
		if !strings.EqualFold(path.Ext(entry.Path), ".gguf") {
			continue
		}
		name := strings.ToUpper(path.Base(entry.Path))
		if strings.HasPrefix(name, "MMPROJ-") {
			projectors = append(projectors, entry)
		} else if containsQuantToken(name, quant) {
			selected = append(selected, entry)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("no GGUF files match quantization %q", quant)
	}
	if len(projectors) == 1 {
		selected = append(selected, projectors[0])
	} else if len(projectors) > 1 {
		return nil, fmt.Errorf("repository has multiple projectors; choose a specific file")
	}
	if len(selected) > 256 {
		return nil, fmt.Errorf("too many GGUF files selected")
	}
	seen := make(map[string]bool, len(selected))
	for _, entry := range selected {
		if err := validateHFFile(entry); err != nil {
			return nil, err
		}
		key := strings.ToLower(entry.Path)
		if seen[key] || total > math.MaxInt64-entry.Size {
			return nil, fmt.Errorf("duplicate or oversized GGUF selection")
		}
		seen[key] = true
		total += entry.Size
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Path < selected[j].Path })
	return selected, nil
}

func validateHFFile(entry HFFile) error {
	name := entry.Path
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\:\x00") ||
		path.Clean(name) != name || entry.Size <= 0 {
		return fmt.Errorf("unsafe or unsized GGUF path %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." || part == "" {
			return fmt.Errorf("unsafe GGUF path %q", name)
		}
	}
	digest, err := hex.DecodeString(entry.SHA256)
	if err != nil || len(digest) != 32 {
		return fmt.Errorf("GGUF file %q lacks a SHA256 digest", name)
	}
	return nil
}

func containsQuantToken(name, quant string) bool {
	for offset := 0; offset < len(name); {
		index := strings.Index(name[offset:], quant)
		if index < 0 {
			return false
		}
		index += offset
		end := index + len(quant)
		before := index == 0 || name[index-1] == '-' || name[index-1] == '_'
		after := end == len(name) || name[end] == '-' || name[end] == '.'
		if before && after {
			return true
		}
		offset = index + 1
	}
	return false
}
