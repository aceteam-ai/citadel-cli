package bench

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/docparse"
)

// Bounds on a page set. They keep a mistaken --pages (a home directory, a photo
// library) from reading without limit.
const (
	MaxPages            = 1000
	MaxGroundTruthBytes = 1 << 20
)

var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true}

// Page is one input image and, when the set has one, its ground-truth Markdown.
type Page struct {
	// Name is the image file name.
	Name        string
	Data        []byte
	ContentType string
	SHA256      string
	// GroundTruth is the reference Markdown; HasGroundTruth says whether the
	// set has a file for this page (an empty file is a reference too).
	GroundTruth    string
	HasGroundTruth bool
	GroundTruthSHA string
}

// PageSet is the ordered input of a run.
type PageSet struct {
	Pages []Page
	// Digest identifies the set: a SHA-256 over every page's name, image hash and
	// ground-truth hash, in name order. Two runs with the same Digest used the
	// same inputs.
	Digest string
	// Warnings lists files that were skipped or unpaired.
	Warnings []string
}

// LoadPageSet reads the images in dir (png, jpg, jpeg, webp) in name order. A
// file with the same base name and a .md extension is that page's ground truth.
// Only regular files directly inside dir are read; subdirectories and symlinks
// are skipped. An image over docparse.MaxInputBytes, a ground-truth file over
// MaxGroundTruthBytes, or more than MaxPages pages is an error, never a silent
// truncation, so the set a report names is the set that ran.
func LoadPageSet(dir string) (*PageSet, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read page directory: %w", err)
	}
	images := map[string]string{} // base -> file name
	gts := map[string]string{}
	var warnings []string
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			if !e.IsDir() {
				warnings = append(warnings, fmt.Sprintf("skipped %s: not a regular file", name))
			}
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		base := strings.TrimSuffix(name, filepath.Ext(name))
		switch {
		case imageExts[ext]:
			if prev, dup := images[base]; dup {
				return nil, fmt.Errorf("%s and %s share the base name %q: ground truth would be ambiguous", prev, name, base)
			}
			images[base] = name
		case ext == ".md":
			gts[base] = name
		}
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("no page images (png, jpg, jpeg, webp) in %s", dir)
	}
	if len(images) > MaxPages {
		return nil, fmt.Errorf("%d pages in %s, limit %d", len(images), dir, MaxPages)
	}
	bases := make([]string, 0, len(images))
	for b := range images {
		bases = append(bases, b)
	}
	sort.Strings(bases)
	for b, f := range gts {
		if _, ok := images[b]; !ok {
			warnings = append(warnings, fmt.Sprintf("ground truth %s has no page image", f))
		}
	}
	sort.Strings(warnings)

	set := &PageSet{Warnings: warnings}
	h := sha256.New()
	for _, b := range bases {
		p, err := loadPage(dir, images[b], gts[b])
		if err != nil {
			return nil, err
		}
		set.Pages = append(set.Pages, *p)
		gt := "-"
		if p.HasGroundTruth {
			gt = p.GroundTruthSHA
		}
		fmt.Fprintf(h, "%s\t%s\t%s\n", p.Name, p.SHA256, gt)
	}
	set.Digest = hex.EncodeToString(h.Sum(nil))
	return set, nil
}

func loadPage(dir, imageName, gtName string) (*Page, error) {
	data, err := readRegular(filepath.Join(dir, imageName), docparse.MaxInputBytes)
	if err != nil {
		return nil, fmt.Errorf("page %s: %w", imageName, err)
	}
	ct := strings.ToLower(strings.SplitN(http.DetectContentType(data), ";", 2)[0])
	switch ct {
	case docparse.ContentTypePNG, docparse.ContentTypeJPEG, docparse.ContentTypeWebP:
	default:
		return nil, fmt.Errorf("page %s: bytes look like %s, not a png, jpeg or webp image", imageName, ct)
	}
	sum := sha256.Sum256(data)
	p := &Page{Name: imageName, Data: data, ContentType: ct, SHA256: hex.EncodeToString(sum[:])}
	if gtName != "" {
		gt, err := readRegular(filepath.Join(dir, gtName), MaxGroundTruthBytes)
		if err != nil {
			return nil, fmt.Errorf("ground truth %s: %w", gtName, err)
		}
		gsum := sha256.Sum256(gt)
		p.GroundTruth = string(gt)
		p.HasGroundTruth = true
		p.GroundTruthSHA = hex.EncodeToString(gsum[:])
	}
	return p, nil
}

// readRegular reads a regular file of at most limit bytes and reads no more than
// limit+1 bytes. Symlinks are refused by LoadPageSet's directory listing (a
// link is not a regular entry), not here: os.Open follows a link swapped in
// after that listing, which a local operator command accepts.
func readRegular(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("over %d bytes", limit)
	}
	return data, nil
}
