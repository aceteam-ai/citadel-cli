// internal/jobs/tei_info.go
//
// The /info-derived embedding identity of a local TEI service
// (aceteam-ai/citadel-cli#1270): the dtype and dimension a peer must confirm
// before its vectors may be mixed into this node's index. The serving side of
// the borrow contract (cmd/borrow.go) advertises this as the embedding
// provider's serviceborrow.EmbeddingSpec; the requester side enforces it via
// serviceborrow.Advertisement.MatchEmbedding.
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

// teiInfoProbeTimeout bounds a single /info probe. It mirrors the embedding
// operation's advisory /info timeout (teiInfoTimeout): the probe is cheap and
// must never stall the caller (the borrow advertisement is best-effort).
const teiInfoProbeTimeout = 5 * time.Second

// teiInfoBodyLimit bounds the /info response body (advisory metadata only).
const teiInfoBodyLimit = 1 << 20

// TEIServiceInfo is the embedding-relevant identity a TEI service reports at
// GET /info. Dtype is the raw dtype token (e.g. TEI's "F32"); comparison
// callers fold aliases via serviceborrow.NormalizeDtype. Dim is the embedding
// dimension taken from the advertised model shape's last axis; 0 means the
// build does not advertise a shape ("unconfirmed"), which a dim-constrained
// borrower then refuses rather than guessing.
type TEIServiceInfo struct {
	Dtype string
	Dim   int
}

// teiServiceInfoResponse is the subset of TEI's /info payload this probe reads.
type teiServiceInfoResponse struct {
	Dtype string  `json:"dtype"`
	Shape []int   `json:"shape"`
}

// FetchTEIServiceInfo probes the TEI service at baseURL and returns its
// dtype/dimension identity. It errors when the service is unreachable, returns
// a non-200, malformed JSON, or reports no dtype — a serving node must never
// advertise an identity it could not confirm (#1270: refuse on mismatch, and
// never advertise an unconfirmed one).
func FetchTEIServiceInfo(ctx context.Context, baseURL string) (TEIServiceInfo, error) {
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
	var info teiServiceInfoResponse
	if err := json.Unmarshal(body, &info); err != nil {
		return TEIServiceInfo{}, fmt.Errorf("decode TEI /info: %w", err)
	}
	if info.Dtype == "" {
		return TEIServiceInfo{}, fmt.Errorf("TEI /info reports no dtype")
	}
	dim := 0
	if n := len(info.Shape); n > 0 && info.Shape[n-1] > 0 {
		dim = info.Shape[n-1]
	}
	return TEIServiceInfo{Dtype: info.Dtype, Dim: dim}, nil
}

// TEIBaseURL exposes the TEI base URL resolution (CITADEL_TEI_URL override,
// else the node default) so callers outside this package probe the SAME TEI
// endpoint the embedding operations use.
func TEIBaseURL() string {
	return teiBaseURL()
}