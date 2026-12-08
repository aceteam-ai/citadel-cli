// internal/jobs/tei_info.go
//
// The /info-derived embedding identity of a local TEI service
// (aceteam-ai/citadel-cli#1270): the model, dtype and dimension a peer must
// confirm before its vectors may be mixed into this node's index. The serving
// side of the borrow contract (cmd/borrow.go) advertises this as the embedding
// provider's identity + serviceborrow.EmbeddingSpec; the requester side
// enforces it via serviceborrow.Advertisement.MatchEmbedding.
package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// teiInfoProbeTimeout bounds a single /info or dimension probe. Both are cheap
// and must never stall the caller (the borrow advertisement is best-effort).
const teiInfoProbeTimeout = 5 * time.Second

// teiInfoBodyLimit bounds the /info response body (advisory metadata only).
const teiInfoBodyLimit = 1 << 20

// teiDimProbeBodyLimit bounds a one-input embedding probe's response body.
const teiDimProbeBodyLimit = 1 << 20

// teiDimProbeInput is the single text the dimension probe embeds. Its content
// is irrelevant; only the returned vector's length is read.
const teiDimProbeInput = "citadel-dim-probe"

// TEIServiceInfo is the embedding-relevant identity a TEI service reports. It
// is read from TWO real TEI surfaces:
//
//   - GET /info supplies Model (TEI's "model_id") and Dtype ("model_dtype").
//   - A one-input POST /v1/embeddings (or the TEI-native /embed) supplies Dim,
//     the length of the returned vector.
//
// Dtype is TEI's raw token (e.g. "float16"); comparison callers fold aliases
// via serviceborrow.NormalizeDtype. Dim is 0 when neither embedding probe
// answered: TEI exposes no other dimension source, so a dim-constrained
// borrower then refuses this peer rather than guessing.
type TEIServiceInfo struct {
	Model string
	Dtype string
	Dim   int
}

// teiServiceInfoResponse is the subset of TEI's /info payload this probe reads.
// TEI's real schema uses "model_id"/"model_dtype" (not "dtype"/"shape").
type teiServiceInfoResponse struct {
	ModelID    string `json:"model_id"`
	ModelDtype string `json:"model_dtype"`
}

// FetchTEIServiceInfo probes the TEI service at baseURL and returns its
// model/dtype/dimension identity. It errors when the service is unreachable,
// returns a non-200, malformed JSON, or reports no model id or dtype — a
// serving node must never advertise an identity it could not confirm (#1270:
// refuse on mismatch, and never advertise an unconfirmed one). A failed
// dimension probe is NOT an error: Dim stays 0 ("not advertised"), which a
// dim-constrained borrower refuses.
func FetchTEIServiceInfo(ctx context.Context, baseURL string) (TEIServiceInfo, error) {
	info, err := fetchTEIInfo(ctx, baseURL)
	if err != nil {
		return TEIServiceInfo{}, err
	}
	info.Dim = fetchTEIDim(ctx, baseURL)
	return info, nil
}

func fetchTEIInfo(ctx context.Context, baseURL string) (TEIServiceInfo, error) {
	infoCtx, cancel := context.WithTimeout(ctx, teiInfoProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(infoCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/info", nil)
	if err != nil {
		return TEIServiceInfo{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return TEIServiceInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return TEIServiceInfo{}, fmt.Errorf("TEI /info returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, teiInfoBodyLimit+1))
	if err != nil {
		return TEIServiceInfo{}, err
	}
	if len(body) > teiInfoBodyLimit {
		return TEIServiceInfo{}, fmt.Errorf("TEI /info body exceeds %d bytes", teiInfoBodyLimit)
	}
	var raw teiServiceInfoResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return TEIServiceInfo{}, fmt.Errorf("decode TEI /info: %w", err)
	}
	model := strings.TrimSpace(raw.ModelID)
	dtype := strings.TrimSpace(raw.ModelDtype)
	if model == "" {
		return TEIServiceInfo{}, fmt.Errorf("TEI /info reports no model_id")
	}
	if dtype == "" {
		return TEIServiceInfo{}, fmt.Errorf("TEI /info reports no model_dtype")
	}
	return TEIServiceInfo{Model: model, Dtype: dtype}, nil
}

// teiDimProbe is one dimension-probe endpoint: the path, its request body, and
// the parser for its response shape.
type teiDimProbe struct {
	path    string
	payload string
	dim     func([]byte) (int, error)
}

// fetchTEIDim reads the embedding dimension from a one-input embedding probe.
// TEI serves both the OpenAI-compatible /v1/embeddings and the native /embed;
// either answers with one vector whose length IS the dimension. Both probes
// fail -> 0 (the documented "not advertised" value).
func fetchTEIDim(ctx context.Context, baseURL string) int {
	probes := []teiDimProbe{
		{
			path:    "/v1/embeddings",
			payload: `{"input":["` + teiDimProbeInput + `"]}`,
			dim:     openAIEmbeddingDim,
		},
		{
			path:    "/embed",
			payload: `{"inputs":["` + teiDimProbeInput + `"]}`,
			dim:     nativeEmbeddingDim,
		},
	}
	for _, probe := range probes {
		dim, err := probeTEIDim(ctx, baseURL, probe)
		if err == nil && dim > 0 {
			return dim
		}
	}
	return 0
}

func probeTEIDim(ctx context.Context, baseURL string, probe teiDimProbe) (int, error) {
	probeCtx, cancel := context.WithTimeout(ctx, teiInfoProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, strings.TrimRight(baseURL, "/")+probe.path, strings.NewReader(probe.payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("TEI %s returned %d", probe.path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, teiDimProbeBodyLimit+1))
	if err != nil {
		return 0, err
	}
	if len(body) > teiDimProbeBodyLimit {
		return 0, fmt.Errorf("TEI %s body exceeds %d bytes", probe.path, teiDimProbeBodyLimit)
	}
	return probe.dim(body)
}

// openAIEmbeddingDim parses the OpenAI-compatible {"data":[{"embedding":[...]}]}
// shape TEI serves at /v1/embeddings.
func openAIEmbeddingDim(body []byte) (int, error) {
	var resp struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, fmt.Errorf("decode TEI /v1/embeddings: %w", err)
	}
	if len(resp.Data) == 0 || len(resp.Data[0].Embedding) == 0 {
		return 0, fmt.Errorf("TEI /v1/embeddings probe returned no vector")
	}
	return len(resp.Data[0].Embedding), nil
}

// nativeEmbeddingDim parses the bare [[...]] shape TEI serves at /embed.
func nativeEmbeddingDim(body []byte) (int, error) {
	var vectors [][]float64
	if err := json.Unmarshal(body, &vectors); err != nil {
		return 0, fmt.Errorf("decode TEI /embed: %w", err)
	}
	if len(vectors) == 0 || len(vectors[0]) == 0 {
		return 0, fmt.Errorf("TEI /embed probe returned no vector")
	}
	return len(vectors[0]), nil
}

// TEIBaseURL exposes the TEI base URL resolution (CITADEL_TEI_URL override,
// else the node default) so callers outside this package probe the SAME TEI
// endpoint the embedding operations use.
func TEIBaseURL() string {
	return teiBaseURL()
}
