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

// A process that dies between Begin and End must still leave one visible record,
// but only once the reservation is old enough that no live process can own it.
func TestMeshChatInterruptedCallIsReleasedByTheSweepOnceStale(t *testing.T) {
	store := openMeterStore(t)
	meter := newUsageMeshChatMeter(store, "n")
	old := meterCall()
	old.Started = time.Now().Add(-time.Hour)
	if _, err := meter.Begin(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	fresh := meterCall()
	fresh.Started = time.Now()
	if _, err := meter.Begin(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	if n := sweepHeldMeshChat(store, time.Now(), heldMeshChatBound); n != 1 {
		t.Fatalf("swept %d, want only the stale reservation", n)
	}
	got, _ := store.QueryUnsynced(10)
	if len(got) != 1 || got[0].Status != "failed" || got[0].ErrorMessage != "interrupted" || got[0].CallerStableID != "nodekey:peer" {
		t.Fatalf("interrupted call not released with its caller: %+v", got)
	}
}

// The sweep waits strictly longer than a metered call may run, so a call that is
// still within its handler deadline is never released as interrupted, even when
// it started at the edge of that deadline and the sweep runs a little late or
// early on a skewed clock.
func TestHeldMeshChatBoundIsAboveTheHandlerDeadline(t *testing.T) {
	if heldMeshChatBound < gateway.MeshChatHandlerDeadline+time.Minute {
		t.Fatalf("heldMeshChatBound %v must exceed the handler deadline %v by a margin", heldMeshChatBound, gateway.MeshChatHandlerDeadline)
	}
	store := openMeterStore(t)
	meter := newUsageMeshChatMeter(store, "n")
	call := meterCall()
	call.Started = time.Now().Add(-gateway.MeshChatHandlerDeadline) // a call right at its deadline
	if _, err := meter.Begin(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	if n := sweepHeldMeshChat(store, time.Now(), heldMeshChatBound); n != 0 {
		t.Fatalf("the sweep released %d reservation(s) for a call still inside its handler deadline", n)
	}
	if got, _ := store.QueryUnsynced(10); len(got) != 0 {
		t.Fatalf("a running call became publishable as interrupted: %+v", got)
	}
}

// The running worker keeps sweeping: a call whose Finalize failed does not stay
// invisible until the next restart. The reservation is fresh when the sweeper
// starts (so the immediate sweep leaves it alone) and only becomes stale later.
func TestMeshChatSweeperReleasesReservationsThatBecomeStaleWhileRunning(t *testing.T) {
	store := openMeterStore(t)
	call := meterCall()
	call.Started = time.Now()
	if _, err := newUsageMeshChatMeter(store, "n").Begin(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startHeldMeshChatSweeper(ctx, store, 2*time.Second, 50*time.Millisecond)
	if got, _ := store.QueryUnsynced(10); len(got) != 0 {
		t.Fatalf("a fresh reservation was released immediately: %+v", got)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := store.QueryUnsynced(10); len(got) == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the sweeper did not release the reservation after it went stale")
}

// A caller-influenced string is bounded again at the adapter, whatever calls it.
func TestMeshChatMeterBoundsEveryCallerControlledString(t *testing.T) {
	store := openMeterStore(t)
	call := meterCall()
	call.Model = strings.Repeat("m", 1<<20)
	call.Caller.StableID = strings.Repeat("s", 1<<20)
	call.Caller.OwnerID = strings.Repeat("o", 1<<20)
	span, err := newUsageMeshChatMeter(store, "n").Begin(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	_ = span.End(gateway.MeshChatResult{Success: true, Completed: time.Now()})
	got, _ := store.QueryUnsynced(10)
	if len(got) != 1 {
		t.Fatalf("got %d records", len(got))
	}
	r := got[0]
	for name, v := range map[string]string{"model": r.Model, "stable id": r.CallerStableID, "owner id": r.CallerOwnerID} {
		if len(v) == 0 || len(v) > maxMeshChatFieldLen {
			t.Errorf("%s stored with length %d, want 1..%d", name, len(v), maxMeshChatFieldLen)
		}
	}
	var size int
	for _, f := range []string{r.Model, r.CallerStableID, r.CallerOwnerID, r.JobID} {
		size += len(f)
	}
	if size > 4*maxMeshChatFieldLen {
		t.Errorf("record carries %d bytes of strings", size)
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

// serve.go opens the usage store itself, so it must also start the sweeper that
// releases reservations a dead process left behind. work.go has the same wiring;
// this pins the standalone gateway path.
func TestServeWiresTheHeldMeshChatSweeper(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "startHeldMeshChatSweeper(ctx, store, heldMeshChatBound, heldMeshChatSweepInterval)") {
		t.Error("serve.go opens the usage store but does not start the held mesh chat sweeper")
	}
}
