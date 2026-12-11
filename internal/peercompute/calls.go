package peercompute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

const (
	embedKind    = "embedding"
	embedSubpath = "/v1/embeddings"
	cacheEmbed   = "embed"
	cacheChat    = "chat"
)

// Embed returns one vector per text from a same-owner peer whose advertised
// embedding service matches EmbedModel, EmbedDtype and EmbedDim exactly. The
// returned model and dim are that vector space. Inputs larger than
// MaxEmbedBatch are sent in several requests.
func (c *Caller) Embed(ctx context.Context, texts []string) ([][]float32, string, int, error) {
	if strings.TrimSpace(c.o.EmbedModel) == "" || serviceborrow.NormalizeDtype(c.o.EmbedDtype) == "" || c.o.EmbedDim <= 0 {
		return nil, "", 0, errors.New("peercompute: EmbedModel, EmbedDtype and EmbedDim must all be set")
	}
	if len(texts) == 0 {
		return nil, c.o.EmbedModel, c.o.EmbedDim, nil
	}
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += c.o.MaxEmbedBatch {
		end := min(start+c.o.MaxEmbedBatch, len(texts))
		vecs, err := c.embedChunk(ctx, texts[start:end])
		if err != nil {
			return nil, "", 0, err
		}
		out = append(out, vecs...)
	}
	return out, c.o.EmbedModel, c.o.EmbedDim, nil
}

type embedRequest struct {
	Input []string `json:"input"`
	Model string   `json:"model"`
}

type embedResponse struct {
	Model string `json:"model"`
	Data  []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (c *Caller) embedChunk(ctx context.Context, texts []string) ([][]float32, error) {
	body, err := json.Marshal(embedRequest{Input: texts, Model: c.o.EmbedModel})
	if err != nil {
		return nil, fmt.Errorf("peercompute: encode embedding request: %w", err)
	}
	if len(body) > maxEmbedRequestBytes {
		return nil, fmt.Errorf("%w: embedding request is %d bytes, over the %d byte limit", ErrRequest, len(body), maxEmbedRequestBytes)
	}
	client := serviceborrow.NewClient(c.o.Gateway, nil)
	var vecs [][]float32
	err = c.run(ctx, "embed", cacheEmbed, c.pickEmbedPeer, func(ctx context.Context, pc *serviceborrow.PeerConn, _ string) attemptResult {
		c.m.bytesSent.Add(int64(len(body)))
		resp, err := client.Borrow(ctx, pc, serviceborrow.BorrowRequest{
			Kind:        embedKind,
			Subpath:     embedSubpath,
			Body:        body,
			ContentType: "application/json",
			JobID:       c.jobID(),
			Priority:    serviceborrow.PriorityBatch,
		})
		if err != nil {
			return attemptResult{class: outPeerFail}
		}
		c.m.bytesReceived.Add(int64(len(resp.Body)))
		if resp.Status < 200 || resp.Status >= 300 {
			class := classifyStatus(resp.Status)
			return attemptResult{
				class:      class,
				status:     resp.Status,
				retryAfter: parseRetryAfter(resp.RetryAfter),
				err:        fmt.Errorf("%w: embedding status %d from peer %s", ErrRequest, resp.Status, pc.NodeName),
			}
		}
		v, verr := c.decodeEmbeddings(resp.Body, len(texts))
		if verr != nil {
			return attemptResult{class: outFatal, status: resp.Status, err: verr}
		}
		vecs = v
		return attemptResult{class: outOK, status: resp.Status, queueDepth: parseQueueDepth(resp.QueueDepth)}
	})
	if err != nil {
		return nil, err
	}
	return vecs, nil
}

// decodeEmbeddings checks the response is exactly one vector of EmbedDim per
// input, each index once, from the expected model. Errors name counts only.
func (c *Caller) decodeEmbeddings(body []byte, n int) ([][]float32, error) {
	var r embedResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("%w: embedding response is not valid JSON (%d bytes)", ErrBadResponse, len(body))
	}
	if m := strings.TrimSpace(r.Model); m != "" && !strings.EqualFold(m, strings.TrimSpace(c.o.EmbedModel)) {
		return nil, fmt.Errorf("%w: embedding response model does not match the requested model", ErrBadResponse)
	}
	if len(r.Data) != n {
		return nil, fmt.Errorf("%w: got %d vectors for %d inputs", ErrBadResponse, len(r.Data), n)
	}
	out := make([][]float32, n)
	for _, d := range r.Data {
		if d.Index < 0 || d.Index >= n || out[d.Index] != nil {
			return nil, fmt.Errorf("%w: vector index %d out of range or repeated", ErrBadResponse, d.Index)
		}
		if len(d.Embedding) != c.o.EmbedDim {
			return nil, fmt.Errorf("%w: vector dimension %d, want %d", ErrBadResponse, len(d.Embedding), c.o.EmbedDim)
		}
		out[d.Index] = d.Embedding
	}
	return out, nil
}

// pickEmbedPeer returns the cached peer, or verifies every listed candidate
// and picks the best one whose advertisement matches the vector space, skipping
// peers that just answered busy when another eligible peer is left.
func (c *Caller) pickEmbedPeer(ctx context.Context) (peerPick, error) {
	if cp, ok := c.cachedPeer(cacheEmbed); ok && !c.recentlyBusy(cp.conn.MeshIP) {
		return peerPick{conn: cp.conn, model: cp.model}, nil
	}
	if c.o.Peers == nil {
		return peerPick{}, ErrNoPeer
	}
	ips, err := c.o.Peers(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return peerPick{}, ctx.Err()
		}
		return peerPick{}, fmt.Errorf("%w: could not list peers", ErrNoPeer)
	}
	want := serviceborrow.ServiceIdentity{Kind: embedKind, Model: c.o.EmbedModel}
	client := serviceborrow.NewClient(c.o.Gateway, nil)
	type cand struct {
		pc  *serviceborrow.PeerConn
		adv *serviceborrow.Advertisement
	}
	var cands []cand
	seen := map[string]bool{}
	cooling := 0
	for _, ip := range ips {
		if ip == "" || seen[ip] {
			continue
		}
		seen[ip] = true
		if c.coolingDown(ip) {
			cooling++
			continue
		}
		pc, err := c.connect(ctx, ip)
		if err != nil {
			if ctx.Err() != nil {
				return peerPick{}, ctx.Err()
			}
			c.m.peersRefused.Add(1)
			c.coolDown(ip, cacheEmbed)
			c.logf("peercompute: embed: candidate not eligible (not a verified same-owner peer or unreachable)")
			continue
		}
		actx, cancel := context.WithTimeout(ctx, c.o.ConnectTimeout)
		adv, err := client.FetchAdvertisement(actx, pc, embedKind)
		cancel()
		if err != nil || adv == nil || !adv.Ready {
			if ctx.Err() != nil {
				return peerPick{}, ctx.Err()
			}
			c.m.peersRefused.Add(1)
			c.logf("peercompute: embed: peer %s has no ready embedding service", pc.NodeName)
			continue
		}
		if err := adv.MatchEmbedding(want, c.o.EmbedDtype, c.o.EmbedDim); err != nil {
			c.m.peersRefused.Add(1)
			c.logf("peercompute: embed: peer %s refused: %v", pc.NodeName, err)
			continue
		}
		cands = append(cands, cand{pc: pc, adv: adv})
	}
	if len(cands) == 0 {
		if cooling > 0 {
			return peerPick{}, fmt.Errorf("%w: %d peer(s) skipped for a cool-down after a failed or refused connection", ErrNoPeer, cooling)
		}
		return peerPick{}, ErrNoPeer
	}
	sort.SliceStable(cands, func(i, j int) bool {
		ri, rj := deviceRank(cands[i].adv.Capacity.Device), deviceRank(cands[j].adv.Capacity.Device)
		if ri != rj {
			return ri > rj
		}
		qi, qj := cands[i].adv.Capacity.QueueDepth, cands[j].adv.Capacity.QueueDepth
		if qi != qj {
			return qi < qj
		}
		return cands[i].pc.MeshIP < cands[j].pc.MeshIP
	})
	preferred, allBusy := preferFresh(cands, func(cd cand) string { return cd.pc.MeshIP }, c.recentlyBusy)
	best := preferred[0]
	c.cachePeer(cacheEmbed, best.pc, best.adv.Identity.Model)
	return peerPick{conn: best.pc, model: best.adv.Identity.Model, allBusy: allBusy}, nil
}

// deviceRank prefers a GPU peer (advisory, never a trust input).
func deviceRank(device string) int {
	switch strings.ToLower(device) {
	case "cuda", "gpu", "rocm":
		return 2
	case "cpu":
		return 1
	}
	return 0
}

// Chat runs one non-streaming chat completion on a same-owner peer that
// advertises ChatModel (or any model when ChatModel is empty) and returns the
// first choice's content and the model that answered. A non-empty jsonSchema
// asks for schema-constrained JSON output.
func (c *Caller) Chat(ctx context.Context, messages []mesh.ChatMessage, jsonSchema json.RawMessage) (string, string, error) {
	if len(messages) == 0 {
		return "", "", errors.New("peercompute: at least one chat message is required")
	}
	if len(jsonSchema) > 0 && !json.Valid(jsonSchema) {
		return "", "", errors.New("peercompute: jsonSchema is not valid JSON")
	}
	var content, answered string
	err := c.run(ctx, "chat", cacheChat, c.pickChatPeer, func(ctx context.Context, pc *serviceborrow.PeerConn, model string) attemptResult {
		body, err := buildChatBody(model, messages, jsonSchema)
		if err != nil {
			return attemptResult{class: outFatal, err: err}
		}
		c.m.bytesSent.Add(int64(len(body)))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, pc.BaseURL+mesh.ChatEndpointPath, bytes.NewReader(body))
		if err != nil {
			return attemptResult{class: outFatal, err: fmt.Errorf("peercompute: build chat request: %w", err)}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
		resp, err := pc.HTTP.Do(req)
		if err != nil {
			return attemptResult{class: outPeerFail}
		}
		defer resp.Body.Close()
		rb, err := io.ReadAll(io.LimitReader(resp.Body, maxChatResponseBytes))
		c.m.bytesReceived.Add(int64(len(rb)))
		if err != nil {
			return attemptResult{class: outPeerFail, status: resp.StatusCode}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return attemptResult{
				class:      classifyStatus(resp.StatusCode),
				status:     resp.StatusCode,
				retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
				err:        fmt.Errorf("%w: chat status %d from peer %s", ErrRequest, resp.StatusCode, pc.NodeName),
			}
		}
		text, m, derr := decodeChat(rb)
		if derr != nil {
			return attemptResult{class: outFatal, status: resp.StatusCode, err: derr}
		}
		if m == "" {
			m = model
		}
		content, answered = text, m
		return attemptResult{class: outOK, status: resp.StatusCode, queueDepth: parseQueueDepth(resp.Header.Get(serviceborrow.HeaderQueueDepth))}
	})
	if err != nil {
		return "", "", err
	}
	return content, answered, nil
}

type chatRequest struct {
	Model          string             `json:"model"`
	Messages       []mesh.ChatMessage `json:"messages"`
	Stream         bool               `json:"stream"`
	ResponseFormat *responseFormat    `json:"response_format,omitempty"`
}

type responseFormat struct {
	Type       string          `json:"type"`
	JSONSchema *jsonSchemaSpec `json:"json_schema,omitempty"`
}

type jsonSchemaSpec struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
	Strict bool            `json:"strict"`
}

func buildChatBody(model string, messages []mesh.ChatMessage, jsonSchema json.RawMessage) ([]byte, error) {
	req := chatRequest{Model: model, Messages: messages}
	if len(jsonSchema) > 0 {
		req.ResponseFormat = &responseFormat{
			Type:       "json_schema",
			JSONSchema: &jsonSchemaSpec{Name: "result", Schema: jsonSchema, Strict: true},
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("peercompute: encode chat request: %w", err)
	}
	if len(body) > maxChatRequestBytes {
		return nil, fmt.Errorf("%w: chat request is %d bytes, over the %d byte limit", ErrRequest, len(body), maxChatRequestBytes)
	}
	return body, nil
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func decodeChat(body []byte) (string, string, error) {
	var r chatResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return "", "", fmt.Errorf("%w: chat response is not valid JSON (%d bytes)", ErrBadResponse, len(body))
	}
	if len(r.Choices) == 0 {
		return "", "", fmt.Errorf("%w: chat response has no choices", ErrBadResponse)
	}
	return r.Choices[0].Message.Content, strings.TrimSpace(r.Model), nil
}

// pickChatPeer returns the cached peer, or the first verified peer (in model,
// then address order) that advertises the wanted model, skipping peers that
// just answered busy when another eligible peer is left. allBusy is set only
// when the peer picked is itself recently busy, so a cooled-down or
// unreachable fresh peer never hides the need to back off.
func (c *Caller) pickChatPeer(ctx context.Context) (peerPick, error) {
	if cp, ok := c.cachedPeer(cacheChat); ok && !c.recentlyBusy(cp.conn.MeshIP) {
		return peerPick{conn: cp.conn, model: cp.model}, nil
	}
	if c.o.ChatModels == nil {
		return peerPick{}, ErrNoPeer
	}
	models, err := c.o.ChatModels(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return peerPick{}, ctx.Err()
		}
		return peerPick{}, fmt.Errorf("%w: could not discover peer models", ErrNoPeer)
	}
	want := strings.TrimSpace(c.o.ChatModel)
	var cands []mesh.ServedModel
	for _, m := range models {
		if m.IP == "" || strings.TrimSpace(m.Model) == "" {
			continue
		}
		if want != "" && !strings.EqualFold(strings.TrimSpace(m.Model), want) {
			continue
		}
		cands = append(cands, m)
	}
	sortCandidates(cands)
	cands, _ = preferFresh(cands, func(m mesh.ServedModel) string { return m.IP }, c.recentlyBusy)
	tried := map[string]bool{}
	cooling := 0
	for _, m := range cands {
		if tried[m.IP] {
			continue
		}
		tried[m.IP] = true
		if c.coolingDown(m.IP) {
			cooling++
			continue
		}
		pc, err := c.connect(ctx, m.IP)
		if err != nil {
			if ctx.Err() != nil {
				return peerPick{}, ctx.Err()
			}
			c.m.peersRefused.Add(1)
			c.coolDown(m.IP, cacheChat)
			c.logf("peercompute: chat: candidate not eligible (not a verified same-owner peer or unreachable)")
			continue
		}
		c.cachePeer(cacheChat, pc, m.Model)
		return peerPick{conn: pc, model: m.Model, allBusy: c.recentlyBusy(m.IP)}, nil
	}
	if cooling > 0 {
		return peerPick{}, fmt.Errorf("%w: %d peer(s) skipped for a cool-down after a failed or refused connection", ErrNoPeer, cooling)
	}
	return peerPick{}, ErrNoPeer
}
