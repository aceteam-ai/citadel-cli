package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/peercompute"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

// e2eEmbeddingUpstream stands in for a loopback TEI: one dim-3 vector per input.
func e2eEmbeddingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			data[i] = item{Index: i, Embedding: []float32{float32(i), 0, 1}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "gte", "data": data})
	}))
	t.Cleanup(s.Close)
	return s
}

// TestPeerComputeE2E_EmbedThroughServingGateway drives the peer compute caller
// against the REAL serving gateway and serving config (gate, batch class,
// receipt, work record). The serving node records one attribution row per call
// carrying byte counts only (no price), and the caller writes no usage of its
// own, so a same-owner call is never billed.
func TestPeerComputeE2E_EmbedThroughServingGateway(t *testing.T) {
	up := e2eEmbeddingUpstream(t)
	servingStore, err := usage.OpenStore(filepath.Join(t.TempDir(), "serving-usage.db"))
	if err != nil {
		t.Fatalf("open serving usage store: %v", err)
	}
	t.Cleanup(func() { _ = servingStore.Close() })

	cfg := buildBorrowServeConfig(borrowServerDeps{
		Signer:      e2eFakeSigner{},
		NodeID:      "serving-fabric-id",
		NodeName:    "serving-node",
		InsertUsage: func(r usage.UsageRecord) error { return servingStore.Insert(r) },
		Providers: map[string]*gateway.BorrowProvider{
			"embedding": {
				Kind:            "embedding",
				Upstream:        addrFromURL(t, up.URL),
				AllowedSubpaths: map[string]bool{"/v1/embeddings": true},
				WorkAction:      "embed_served",
				Identity: func() serviceborrow.ServiceIdentity {
					return serviceborrow.ServiceIdentity{Kind: "embedding", Model: "gte"}
				},
				Capacity:  func() serviceborrow.Capacity { return serviceborrow.Capacity{Device: "cuda"} },
				Ready:     func() bool { return true },
				Embedding: func() *serviceborrow.EmbeddingSpec { return &serviceborrow.EmbeddingSpec{Dtype: "F32", Dim: 3} },
			},
		},
	})
	gw := gateway.NewServer(gateway.Config{Port: 0, NodeName: "serving-node"})
	gw.SetMeshResolver(e2eSameOwnerResolver{})
	gw.SetBorrowServer(cfg)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gw.AddListener(ln)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = gw.Start(ctx) }()

	caller, err := peercompute.New(peercompute.Options{
		Gateway:       e2eOneConnGateway{baseURL: "http://" + ln.Addr().String()},
		Peers:         func(context.Context) ([]string, error) { return []string{"100.64.0.9"}, nil },
		EmbedModel:    "gte",
		EmbedDtype:    "float32",
		EmbedDim:      3,
		MaxEmbedBatch: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	vecs, model, dim, err := caller.Embed(ctx, []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("Embed through the serving gateway: %v", err)
	}
	if len(vecs) != 3 || model != "gte" || dim != 3 {
		t.Fatalf("got %d vectors, model %q, dim %d", len(vecs), model, dim)
	}

	records, err := servingStore.QueryUnsynced(100)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("serving ledger has %d records, want 2 (one per request)", len(records))
	}
	for _, r := range records {
		keys := make([]string, 0, len(r.Units))
		for k := range r.Units {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) != 3 || keys[0] != "request_bytes" || keys[1] != "requests" || keys[2] != "response_bytes" {
			t.Fatalf("serving units = %v, want byte counts and a request count only", r.Units)
		}
		if r.RequestBytes == 0 || r.ResponseBytes == 0 || r.PromptTokens != 0 || r.TotalTokens != 0 {
			t.Fatalf("serving record = %+v, want byte counts only", r)
		}
	}
	if m := caller.Metrics(); m.Successes != 2 || m.Busy != 0 {
		t.Fatalf("caller metrics = %+v", m)
	}
}
