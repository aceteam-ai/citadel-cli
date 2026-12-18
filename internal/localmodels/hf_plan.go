package localmodels

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// HFModelRef is an unambiguous model repository. Metadata resolution pins
// Revision to a commit before any file transfer begins.
type HFModelRef struct {
	Repo     string
	Revision string
}

// ParseHFModelRef accepts a model repository, repository URL, or pinned file
// link. Other hosts and ambiguous revisions are refused.
func ParseHFModelRef(input string) (HFModelRef, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return HFModelRef{}, fmt.Errorf("model repository is required")
	}
	revision := "main"
	if strings.Contains(input, "://") {
		u, err := url.Parse(input)
		if err != nil || u.Scheme != "https" || u.Host != "huggingface.co" ||
			u.User != nil || u.Fragment != "" {
			return HFModelRef{}, fmt.Errorf("model link must be a Hugging Face repository URL")
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 5 && (parts[2] == "blob" || parts[2] == "resolve") {
			if u.RawQuery != "" && u.RawQuery != "download=true" {
				return HFModelRef{}, fmt.Errorf("unsupported model file link query")
			}
			revision = parts[3]
			if !safeHFRevision(revision) {
				return HFModelRef{}, fmt.Errorf("model file link needs main or a commit revision")
			}
			for _, part := range parts[4:] {
				if !safeHFSegment(part) {
					return HFModelRef{}, fmt.Errorf("unsafe model file link")
				}
			}
			input = parts[0] + "/" + parts[1]
		} else {
			if u.RawQuery != "" {
				return HFModelRef{}, fmt.Errorf("unsupported model repository query")
			}
			input = strings.Trim(u.Path, "/")
		}
	}
	parts := strings.Split(input, "/")
	if len(parts) != 2 || !safeHFSegment(parts[0]) || !safeHFSegment(parts[1]) {
		return HFModelRef{}, fmt.Errorf("model link must identify one org/repository")
	}
	return HFModelRef{Repo: strings.Join(parts, "/"), Revision: revision}, nil
}

func safeHFRevision(value string) bool {
	if value == "main" {
		return true
	}
	digest, err := hex.DecodeString(value)
	return err == nil && len(digest) == 20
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
	Path    string
	Size    int64
	SHA256  string
	GitSHA1 string
}

var hfShardName = regexp.MustCompile(`(?i)^(.*)-([0-9]{5})-of-([0-9]{5})\.gguf$`)

var errNoGGUF = errors.New("no GGUF files match quantization")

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
		return nil, fmt.Errorf("%w %q", errNoGGUF, quant)
	}
	if len(projectors) > 0 {
		choice := projectors
		if len(projectors) > 1 {
			choice = nil
			for _, projector := range projectors {
				if strings.EqualFold(path.Base(projector.Path), "mmproj-F16.gguf") {
					choice = append(choice, projector)
				}
			}
		}
		if len(choice) != 1 {
			return nil, fmt.Errorf("repository has ambiguous projectors")
		}
		selected = append(selected, choice[0])
	}
	if len(selected) > 256 {
		return nil, fmt.Errorf("too many GGUF files selected")
	}
	if err := validateHFShards(selected); err != nil {
		return nil, err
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

func validateHFShards(files []HFFile) error {
	type shardSet struct {
		total int
		seen  map[int]bool
	}
	sets := map[string]*shardSet{}
	for _, file := range files {
		name := path.Base(file.Path)
		if strings.HasPrefix(strings.ToUpper(name), "MMPROJ-") {
			continue
		}
		match := hfShardName.FindStringSubmatch(name)
		if match == nil {
			if strings.Contains(strings.ToLower(name), "-of-") {
				return fmt.Errorf("invalid GGUF shard name %q", name)
			}
			continue
		}
		index, _ := strconv.Atoi(match[2])
		total, _ := strconv.Atoi(match[3])
		if total < 2 || total > 256 || index < 1 || index > total {
			return fmt.Errorf("invalid GGUF shard number in %q", name)
		}
		key := path.Join(path.Dir(file.Path), strings.ToLower(match[1]))
		set := sets[key]
		if set == nil {
			set = &shardSet{total: total, seen: map[int]bool{}}
			sets[key] = set
		}
		if set.total != total || set.seen[index] {
			return fmt.Errorf("conflicting GGUF shards for %q", key)
		}
		set.seen[index] = true
	}
	for name, set := range sets {
		if len(set.seen) != set.total {
			return fmt.Errorf("incomplete GGUF shard set %q", name)
		}
	}
	return nil
}

func validateHFFile(entry HFFile) error {
	name := entry.Path
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\:\x00<>\"|?*") ||
		path.Clean(name) != name || entry.Size <= 0 {
		return fmt.Errorf("unsafe or unsized GGUF path %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." || part == "" || strings.HasSuffix(part, ".") ||
			strings.HasSuffix(part, " ") || windowsDeviceName(part) {
			return fmt.Errorf("unsafe GGUF path %q", name)
		}
		for _, c := range part {
			if c < 32 || c == 127 {
				return fmt.Errorf("unsafe GGUF path %q", name)
			}
		}
	}
	if entry.SHA256 != "" {
		digest, err := hex.DecodeString(entry.SHA256)
		if err != nil || len(digest) != 32 {
			return fmt.Errorf("GGUF file %q has invalid SHA256", name)
		}
		return nil
	}
	if entry.GitSHA1 != "" {
		digest, err := hex.DecodeString(entry.GitSHA1)
		if err == nil && len(digest) == 20 {
			return nil
		}
	}
	return fmt.Errorf("GGUF file %q lacks a verifiable digest", name)
}

func windowsDeviceName(segment string) bool {
	base := strings.ToUpper(strings.SplitN(segment, ".", 2)[0])
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	return len(base) == 4 && base[3] >= '1' && base[3] <= '9' &&
		(base[:3] == "COM" || base[:3] == "LPT")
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
