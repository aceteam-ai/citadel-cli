// internal/jobs/basalt_pull.go
//
// MODEL_CACHE_PULL for the basalt engine (citadel-cli#2613).
package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/cacheindex"
	"github.com/aceteam-ai/citadel-cli/services"
)

// pullBasalt downloads one .basalt pack into the basalt model store. modelName
// is a repo id, or repo:NAME where NAME is a quantization or the pack's own
// name. A repo often holds several packs of tens of gigabytes each, so the pull
// always resolves to exactly one (services.SelectBasaltPack) and refuses an
// ambiguous reference instead of fetching them all.
func (h *ModelCachePullHandler) pullBasalt(ctx JobContext, jobID, modelName string, payload map[string]string) ([]byte, error) {
	repo, quant, err := services.ParseGGUFRef(modelName)
	if err != nil {
		return nil, err
	}
	if !validHFRepoID(repo) {
		return nil, ErrUnsafeModelPath
	}
	if !validModelCachePullPatterns(payload) {
		return nil, ErrUnsafeModelArgument
	}
	store, err := modelStoreFor("basalt")
	if err != nil {
		return nil, err
	}
	if !store.Custom {
		if err := refusePinnedPayloadWithoutStore(payload, "basalt"); err != nil {
			return nil, err
		}
		if err := checkDefaultCacheDirWritable(ctx, jobID, store.Root); err != nil {
			return nil, err
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx.Context(), hfMetadataTimeout)
	entries, err := hfRepoTreeFn(reqCtx, repo)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("cannot select a pack of %q: %w", repo, err)
	}
	allow, ignore := parseModelCachePullPatterns(payload)
	sizes := map[string]int64{}
	var files []string
	for _, e := range entries {
		if e.Type == "file" && patternsInclude(e.Path, allow, ignore) {
			files = append(files, e.Path)
			sizes[e.Path] = e.fileSize()
		}
	}
	pack, err := services.SelectBasaltPack(files, "", quant)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", repo, err)
	}
	var total int64
	reqs := make([]storeRequest, 0, len(pack))
	for _, f := range pack {
		total += sizes[f]
		reqs = append(reqs, storeRequest{Path: f, Size: sizes[f], SizeKnown: true})
	}

	if store.Custom {
		if handled, out, err := gateModelStore(ctx, jobID, store, repo, modelName, payload, reqs, false); handled {
			return out, err
		}
	}
	// Nothing below runs against a store Citadel may not write, and the download
	// goes to the root approved above, never one resolved again.
	if store.ReadOnly() {
		return nil, fmt.Errorf("%w: %s (%s)", ErrModelStoreReadOnly, store.Root, store.ReadOnlyReason)
	}
	bin, err := resolveHFDownloader()
	if err != nil {
		return nil, err
	}
	if _, _, err := runGGUFDiskPreflightIn(ctx, store.Root, repo, pack, nil, parseMinHeadroomBytes(payload, diskSafetyMarginBytes)); err != nil {
		return nil, err
	}

	ctx.Log("info", "     - [Job %s] Pulling Basalt pack %s of '%s' into %s via %s", jobID, pack[0], repo, store.Root, bin)
	output, err := BuildLlamaCppGGUFDownloadCommand(bin, repo, store.Root, pack, nil).CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("hf download failed: %w", err)
	}
	// A zero exit is not proof of a download (citadel #566), so check the files.
	check, err := checkStoreFiles(ctx.Context(), store, repo, "", reqs)
	if err != nil {
		return output, err
	}
	if len(check.Missing) > 0 {
		return output, fmt.Errorf("hf download reported success but is missing: %s; output: %s",
			summarizeMissing(check.Missing), strings.TrimSpace(string(output)))
	}

	if !store.Custom {
		recordBasaltPack(ctx, jobID, repo, store.Root, pack)
	}
	return json.Marshal(modelCachePullResult{Status: "cached", ModelName: modelName, SizeBytes: total, Engine: "basalt"})
}

// recordBasaltPack indexes the pack under its repo id, keeping the packs of the
// same repo an earlier pull recorded that are still on disk.
func recordBasaltPack(ctx JobContext, jobID, repo, dir string, pack []string) {
	store := cacheIndexFn()
	if store == nil {
		return
	}
	candidates := slices.Clone(pack)
	if existing, ok := store.Snapshot().Lookup(services.BasaltCacheDirName, repo); ok {
		candidates = append(candidates, existing.Files...)
	}
	slices.Sort(candidates)
	var files []string
	var size int64
	for _, f := range slices.Compact(candidates) {
		if info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err == nil && info.Mode().IsRegular() {
			files = append(files, f)
			size += info.Size()
		}
	}
	upsertCacheIndexEntry(ctx, jobID, cacheindex.Entry{
		CacheDir:  services.BasaltCacheDirName,
		Family:    services.CacheFamilyGGUFDir,
		Model:     repo,
		Engine:    "basalt",
		Files:     files,
		SizeBytes: size,
	})
}
