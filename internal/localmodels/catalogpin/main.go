// Command catalogpin regenerates the curated local model catalog compiled into
// every Citadel release (issue #2154, slice 5 of #2148).
//
// Usage, from a repository checkout with network access:
//
//	go run ./internal/localmodels/catalogpin
//
// The curated set lives in this script. For every entry the script resolves
// the upstream repository's default-branch commit SHA (the immutable
// revision), the pinned GGUF file's exact byte size and SHA256 (from the
// Hugging Face LFS pointer metadata, so no model bytes are downloaded), and
// the repository license. It writes internal/localmodels/catalog.json,
// sorted by repository, and refuses to write a catalog with any invalid pin.
// Commit the regenerated catalog.json with the script change.
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"time"
)

const apiBase = "https://huggingface.co/api"

// curated is the pinned set of models. Add entries here only after reviewing
// the license; the script refuses gated repositories.
var curated = []struct{ repo, file string }{
	{"Qwen/Qwen2.5-0.5B-Instruct-GGUF", "qwen2.5-0.5b-instruct-q4_k_m.gguf"},
	{"Qwen/Qwen2.5-1.5B-Instruct-GGUF", "qwen2.5-1.5b-instruct-q4_k_m.gguf"},
	{"Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF", "qwen2.5-coder-1.5b-instruct-q4_k_m.gguf"},
}

type catalogFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type catalogModel struct {
	Repo     string        `json:"repo"`
	Revision string        `json:"revision"`
	License  string        `json:"license"`
	Files    []catalogFile `json:"files"`
}

var (
	revisionRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256RE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	licenseRE  = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
)

func main() {
	models := make([]catalogModel, 0, len(curated))
	client := &http.Client{Timeout: 2 * time.Minute}
	for _, entry := range curated {
		model, err := pinModel(client, apiBase, entry.repo, entry.file)
		if err != nil {
			fail(err)
		}
		models = append(models, model)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Repo < models[j].Repo })

	encoded, err := json.MarshalIndent(models, "", "  ")
	if err != nil {
		fail(err)
	}
	encoded = append(encoded, '\n')
	outPath := "internal/localmodels/catalog.json"
	if len(os.Args) > 1 {
		outPath = os.Args[1]
	}
	if err := os.WriteFile(outPath, encoded, 0644); err != nil {
		fail(fmt.Errorf("write %s: %w", outPath, err))
	}
	fmt.Printf("wrote %s with %d models\n", outPath, len(models))
}

func pinModel(client *http.Client, base, repo, file string) (catalogModel, error) {
	var info struct {
		ID       string `json:"id"`
		Sha      string `json:"sha"`
		Gated    any    `json:"gated"`
		CardData struct {
			License string `json:"license"`
		} `json:"cardData"`
	}
	if err := getJSON(client, base+"/models/"+repo, &info); err != nil {
		return catalogModel{}, fmt.Errorf("%s: %w", repo, err)
	}
	if info.ID != repo {
		return catalogModel{}, fmt.Errorf("%s: upstream id %q differs", repo, info.ID)
	}
	switch gated := info.Gated.(type) {
	case nil:
	case bool:
		if gated {
			return catalogModel{}, fmt.Errorf("%s: repository is gated", repo)
		}
	case string:
		if gated != "false" {
			return catalogModel{}, fmt.Errorf("%s: repository is gated (%q)", repo, gated)
		}
	default:
		return catalogModel{}, fmt.Errorf("%s: unexpected gated field %T", repo, info.Gated)
	}
	if !revisionRE.MatchString(info.Sha) {
		return catalogModel{}, fmt.Errorf("%s: revision %q is not a commit SHA", repo, info.Sha)
	}
	if !licenseRE.MatchString(info.CardData.License) {
		return catalogModel{}, fmt.Errorf("%s: invalid license %q", repo, info.CardData.License)
	}

	var tree []struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
		LFS  *struct {
			OID  string `json:"oid"`
			Size int64  `json:"size"`
		} `json:"lfs"`
	}
	if err := getJSON(client, base+"/models/"+repo+"/tree/"+info.Sha+"?recursive=true", &tree); err != nil {
		return catalogModel{}, fmt.Errorf("%s tree: %w", repo, err)
	}
	for _, entry := range tree {
		if entry.Path != file {
			continue
		}
		if entry.LFS == nil {
			return catalogModel{}, fmt.Errorf("%s: file %s is not an LFS object", repo, file)
		}
		if !sha256RE.MatchString(entry.LFS.OID) {
			return catalogModel{}, fmt.Errorf("%s: file %s has invalid digest %q", repo, file, entry.LFS.OID)
		}
		if entry.LFS.Size <= 0 || entry.LFS.Size != entry.Size {
			return catalogModel{}, fmt.Errorf("%s: file %s has inconsistent sizes", repo, file)
		}
		return catalogModel{
			Repo:     repo,
			Revision: info.Sha,
			License:  info.CardData.License,
			Files:    []catalogFile{{Name: file, Size: entry.LFS.Size, SHA256: entry.LFS.OID}},
		}, nil
	}
	return catalogModel{}, fmt.Errorf("%s: file %s not found in repository", repo, file)
}

func getJSON(client *http.Client, address string, out any) error {
	if _, err := url.Parse(address); err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", response.StatusCode, address)
	}
	return json.NewDecoder(response.Body).Decode(out)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "catalogpin:", err)
	os.Exit(1)
}
