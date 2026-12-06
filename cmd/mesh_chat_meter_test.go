package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

func openMeterStore(t *testing.T) *usage.Store {
	t.Helper()
	store, err := usage.OpenStore(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func meterCall() gateway.MeshChatCall {
	return gateway.MeshChatCall{
		Caller:       gateway.MeshPeerIdentity{StableID: "nodekey:peer", OwnerID: "userid:7", NodeName: "peer-display"},
		Path:         "/v1/chat/completions",
		Model:        "qwen-test",
		RequestBytes: 321,
		Started:      time.Now().Add(-2 * time.Second),
	}
}

func TestMeshChatMeterWritesOneDrainableRecord(t *testing.T) {
	store := openMeterStore(t)
	meter := newUsageMeshChatMeter(store, "this-node")

	span, err := meter.Begin(context.Background(), meterCall())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := store.QueryUnsynced(10); len(got) != 0 {
		t.Fatalf("a reserved call must not drain before it finishes: %+v", got)
	}
	err = span.End(gateway.MeshChatResult{
		Engine: "vllm", HTTPStatus: 200, Success: true, Streamed: true,
		PromptTokens: 5, CompletionTokens: 9, TotalTokens: 14, UsageReported: true,
		ResponseBytes: 777, Completed: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	var published []usage.UsageRecord
	syncer := usage.NewSyncer(usage.SyncerConfig{Store: store, PublishFn: func(_ context.Context, rs []usage.UsageRecord) error {
		published = append(published, rs...)
		return nil
	}})
	syncer.SyncOnce(context.Background())
	syncer.SyncOnce(context.Background())
	if len(published) != 1 {
		t.Fatalf("want exactly one published record, got %d", len(published))
	}
	r := published[0]
	if r.JobType != "mesh_chat" || r.Backend != "vllm" || r.Model != "qwen-test" || r.Status != "success" || r.NodeID != "this-node" {
		t.Errorf("record fields wrong: %+v", r)
	}
	if r.CallerStableID != "nodekey:peer" || r.CallerOwnerID != "userid:7" {
		t.Errorf("caller identity wrong: %+v", r)
	}
	if r.PromptTokens != 5 || r.CompletionTokens != 9 || r.TotalTokens != 14 || r.DurationMs < 1000 {
		t.Errorf("tokens/duration wrong: %+v", r)
	}
	if r.Units["usage_reported"] != 1 || r.Units["streamed"] != 1 || r.Units["response_bytes"] != 777 {
		t.Errorf("units wrong: %+v", r.Units)
	}
	if !strings.HasPrefix(r.JobID, "meshchat-") {
		t.Errorf("job id %q", r.JobID)
	}
	p := usageRecordPayload(r)
	if p.CallerNodeID != "nodekey:peer" || p.CallerOwnerID != "userid:7" {
		t.Errorf("caller identity not on the wire payload: %+v", p)
	}
}

func TestMeshChatMeterRecordsFailureWithFixedCodeOnly(t *testing.T) {
	store := openMeterStore(t)
	span, err := newUsageMeshChatMeter(store, "n").Begin(context.Background(), meterCall())
	if err != nil {
		t.Fatal(err)
	}
	_ = span.End(gateway.MeshChatResult{HTTPStatus: 502, Err: "http_502", Completed: time.Now()})
	got, _ := store.QueryUnsynced(10)
	if len(got) != 1 || got[0].Status != "failed" || got[0].ErrorMessage != "http_502" {
		t.Fatalf("failure not recorded: %+v", got)
	}
}

func TestMeshChatMeterFailsClosedWithoutAWritableStore(t *testing.T) {
	if _, err := newUsageMeshChatMeter(nil, "n").Begin(context.Background(), meterCall()); err == nil {
		t.Error("no store: Begin must fail so the gateway refuses the call")
	}
	store := openMeterStore(t)
	meter := newUsageMeshChatMeter(store, "n")
	_ = store.Close()
	if _, err := meter.Begin(context.Background(), meterCall()); err == nil {
		t.Error("unwritable store: Begin must fail so the gateway refuses the call")
	}
}

func TestMeshChatMeterJobIDsAreRandom(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		id, err := randomMeshChatJobID()
		if err != nil || seen[id] {
			t.Fatalf("job id collision or error: %q %v", id, err)
		}
		seen[id] = true
	}
}

// A process that dies between Begin and End must still leave one visible record.
func TestMeshChatInterruptedCallIsReleasedAtStartup(t *testing.T) {
	store := openMeterStore(t)
	if _, err := newUsageMeshChatMeter(store, "n").Begin(context.Background(), meterCall()); err != nil {
		t.Fatal(err)
	}
	releaseHeldMeshChat(store, time.Now())
	got, _ := store.QueryUnsynced(10)
	if len(got) != 1 || got[0].Status != "failed" || got[0].ErrorMessage != "interrupted" || got[0].CallerStableID != "nodekey:peer" {
		t.Fatalf("interrupted call not released with its caller: %+v", got)
	}
}

// Every production gateway that serves chat must also wire the meter, or a peer
// call would be refused (best case) or, if the wiring ever defaulted open, served
// unseen. This pins the wiring at the two construction sites.
func TestEveryChatGatewayWiresTheMeshChatMeter(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var sites int
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), ".SetChatRouter(") {
			continue
		}
		sites++
		if !strings.Contains(string(src), ".SetMeshChatMeter(") {
			t.Errorf("%s routes chat through a gateway but never calls SetMeshChatMeter", f)
		}
	}
	if sites < 2 {
		t.Fatalf("expected the work and serve gateways, found %d chat-routing site(s)", sites)
	}
}
