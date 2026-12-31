package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/services"
)

// pleFilePayloadKey optionally names one extra GGUF a llamampere pull fetches
// after the model: the per-layer-embedding file its `--ple` flag loads, which
// upstream publishes in a separate repo. The value is <org>/<repo>/<file>.gguf.
// The operator still passes the flag through `extra_args`
// (aceteam-ai/citadel-cli#2612).
const pleFilePayloadKey = "ple_file"

type pleFile struct{ repo, path string }

// parsePLEFile reads and validates the key before anything is downloaded. It
// returns nil when the key is absent, and refuses it for any other engine
// rather than ignoring a file the caller expects to find.
func parsePLEFile(engine string, payload map[string]string) (*pleFile, error) {
	v := payload[pleFilePayloadKey]
	if v == "" {
		return nil, nil
	}
	if engine != "llamampere" {
		return nil, fmt.Errorf("%s is only supported for engine llamampere, not %q", pleFilePayloadKey, engine)
	}
	parts := strings.SplitN(v, "/", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: %s must be <org>/<repo>/<file>.gguf", ErrUnsafeModelPath, pleFilePayloadKey)
	}
	f := &pleFile{repo: parts[0] + "/" + parts[1], path: parts[2]}
	if !validHFRepoID(f.repo) || !strings.HasSuffix(strings.ToLower(f.path), ".gguf") || !servableGGUFTreePath(f.path) {
		return nil, fmt.Errorf("%w: %s must be <org>/<repo>/<file>.gguf", ErrUnsafeModelPath, pleFilePayloadKey)
	}
	return f, nil
}

// pullPLEFile fetches the side file through the same pull as the model (store
// gate, disk preflight, cache index), limited to that one exact path, and adds
// its size to the model's result. A revision or checksum the payload pins
// describes the model repo, so none of it is passed on.
func (h *ModelCachePullHandler) pullPLEFile(ctx JobContext, jobID, engine string, f *pleFile, payload map[string]string, modelOut []byte) ([]byte, error) {
	allow, err := json.Marshal([]string{f.path})
	if err != nil {
		return nil, err
	}
	side := map[string]string{"allow_patterns": string(allow)}
	if v, ok := payload["min_headroom_bytes"]; ok {
		side["min_headroom_bytes"] = v
	}
	out, err := h.pullLlamaCppGGUF(ctx, jobID, f.repo, engine, side)
	if err != nil {
		return out, fmt.Errorf("the model was pulled, but its side file %s was not: %w", f.path, err)
	}
	// The downloader exits 0 when an include matches nothing, and the store is
	// not empty after the model pull, so check for the file itself.
	if store, err := modelStoreFor(engine); err != nil {
		return nil, err
	} else if !store.Custom {
		if fi, err := os.Stat(filepath.Join(store.Root, filepath.FromSlash(f.path))); err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("the model was pulled, but %w: %s has no file %s", services.ErrGGUFNotFound, f.repo, f.path)
		}
	}
	var model, extra modelCachePullResult
	if err := json.Unmarshal(modelOut, &model); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(out, &extra); err != nil {
		return nil, err
	}
	model.SizeBytes += extra.SizeBytes
	return json.Marshal(model)
}
