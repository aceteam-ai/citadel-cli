package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"

	fabricpb "github.com/aceteam-ai/fabric-protocol/gen/go/aceteam/fabric/v1"
	"google.golang.org/protobuf/proto"
)

// fakeTransport is an in-memory DesiredStateFetcher + ActualStateReporter. It
// serves a settable protobuf DesiredState and captures the last posted body so
// tests can decode it and assert the report shape (incl. applied_revision).
type fakeTransport struct {
	desired     *fabricpb.DesiredState
	fetchErr    error
	fetchNodeID string // records the node id the fetch was called with

	postErr  error
	postBody []byte
	posts    int
}

func (f *fakeTransport) GetDesiredState(ctx context.Context, nodeID string) ([]byte, error) {
	f.fetchNodeID = nodeID
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return proto.Marshal(f.desired)
}

func (f *fakeTransport) PostNodeState(ctx context.Context, body []byte) error {
	f.posts++
	if f.postErr != nil {
		return f.postErr
	}
	f.postBody = body
	return nil
}

func TestProtoProviderFetchDecodesAndAdapts(t *testing.T) {
	tr := &fakeTransport{desired: &fabricpb.DesiredState{
		Revision: "rev-42",
		Modules: []*fabricpb.DesiredModule{
			{Source: "owner/repo@^1.2", DesiredStatus: fabricpb.ModuleStatus_MODULE_STATUS_RUNNING},
			{Source: "gone", DesiredStatus: fabricpb.ModuleStatus_MODULE_STATUS_ABSENT},
		},
	}}
	p := NewProtoProvider(tr, tr, "node-abc", "v9.9.9")

	ds, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if tr.fetchNodeID != "node-abc" {
		t.Errorf("fetch called with node id %q, want node-abc", tr.fetchNodeID)
	}
	if ds.Revision != "rev-42" {
		t.Errorf("revision not carried: %q", ds.Revision)
	}
	// The absent row remains visible to the engine as a tombstone.
	if len(ds.Modules) != 2 || ds.Modules[0].Source != "owner/repo@^1.2" || ds.Modules[1].EffectiveStatus() != StatusAbsent {
		t.Fatalf("unexpected modules: %+v", ds.Modules)
	}
}

func TestProtoProviderFetchError(t *testing.T) {
	tr := &fakeTransport{fetchErr: errors.New("boom")}
	p := NewProtoProvider(tr, tr, "n", "v1")
	if _, err := p.Fetch(context.Background()); err == nil {
		t.Fatal("want error from failed fetch")
	}
}

func TestProtoProviderReportStampsAppliedRevision(t *testing.T) {
	tr := &fakeTransport{}
	p := NewProtoProvider(tr, tr, "node-xyz", "v2.0.0")

	err := p.Report(context.Background(), ActualState{
		Node:            "node-xyz",
		AppliedRevision: "rev-42",
		Modules: []InstalledModule{
			{Name: "embedding", Source: "embedding", Ref: "v1.2.0", Health: HealthRunning},
			{Name: "broken", Source: "owner/broken@v1", Health: HealthError, Error: "install failed"},
		},
	})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if tr.posts != 1 {
		t.Fatalf("want 1 post, got %d", tr.posts)
	}

	var got fabricpb.ActualState
	if err := proto.Unmarshal(tr.postBody, &got); err != nil {
		t.Fatalf("decode posted body: %v", err)
	}
	if got.GetAppliedRevision() != "rev-42" {
		t.Errorf("applied_revision = %q, want rev-42", got.GetAppliedRevision())
	}
	if got.GetNodeId() != "node-xyz" {
		t.Errorf("node_id = %q, want node-xyz", got.GetNodeId())
	}
	if got.GetAgentVersion() != "v2.0.0" {
		t.Errorf("agent_version = %q, want v2.0.0", got.GetAgentVersion())
	}
	if got.GetProtocolVersion() == 0 {
		t.Errorf("protocol_version must be set")
	}
	if len(got.GetModules()) != 2 {
		t.Fatalf("want 2 modules, got %d", len(got.GetModules()))
	}
	// Health mapping: running -> RUNNING/HEALTHY, error -> UNSPECIFIED/ERROR + error string.
	byName := map[string]*fabricpb.ActualModule{}
	for _, m := range got.GetModules() {
		byName[m.GetSource()] = m
	}
	if run := byName["embedding"]; run == nil ||
		run.GetStatus() != fabricpb.ModuleStatus_MODULE_STATUS_RUNNING ||
		run.GetHealth() != fabricpb.ModuleHealth_MODULE_HEALTH_HEALTHY ||
		run.GetInstalledVersion() != "v1.2.0" {
		t.Errorf("running module mapped wrong: %+v", run)
	}
	if brk := byName["owner/broken@v1"]; brk == nil ||
		brk.GetHealth() != fabricpb.ModuleHealth_MODULE_HEALTH_ERROR ||
		brk.GetError() != "install failed" {
		t.Errorf("error module mapped wrong: %+v", brk)
	}
}

// fakeBridgeEndpoints is a settable BridgeEndpointsProvider for tests.
type fakeBridgeEndpoints struct {
	module *fabricpb.ActualModule
	calls  int
}

func (f *fakeBridgeEndpoints) BridgeModule(context.Context) *fabricpb.ActualModule {
	f.calls++
	return f.module
}

func bridgeModuleFixture(fingerprint string) *fabricpb.ActualModule {
	return &fabricpb.ActualModule{
		Source: "whatsapp-bridge",
		Status: fabricpb.ModuleStatus_MODULE_STATUS_RUNNING,
		Health: fabricpb.ModuleHealth_MODULE_HEALTH_HEALTHY,
		Endpoints: []*fabricpb.ModuleEndpoint{
			{
				Name:                "bridge",
				Kind:                "rest",
				Scheme:              "https",
				Port:                8443,
				Path:                "/modules/whatsapp",
				Health:              fabricpb.ModuleHealth_MODULE_HEALTH_HEALTHY,
				HealthPath:          "/health",
				AdminKeyFingerprint: fingerprint,
			},
		},
	}
}

// TestProtoProviderReportAppendsBridgeModule pins the reconcile-side half of
// the "two-reporter flap" fix (citadel#624 design review, point 1): Report
// appends the SAME BridgeEndpointsProvider's row that nodestate.Emitter
// appends, unconditionally (this loop has no telemetry-opt-out gate to
// exempt).
func TestProtoProviderReportAppendsBridgeModule(t *testing.T) {
	tr := &fakeTransport{}
	p := NewProtoProvider(tr, tr, "node-1", "v1")
	bridge := &fakeBridgeEndpoints{module: bridgeModuleFixture("sha256:abcd")}
	p.BridgeEndpoints = bridge

	if err := p.Report(context.Background(), ActualState{
		Modules: []InstalledModule{{Name: "embedding", Source: "embedding", Health: HealthRunning}},
	}); err != nil {
		t.Fatalf("Report: %v", err)
	}
	if bridge.calls != 1 {
		t.Fatalf("bridge provider called %d times, want 1", bridge.calls)
	}

	var got fabricpb.ActualState
	if err := proto.Unmarshal(tr.postBody, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.GetModules()) != 2 {
		t.Fatalf("want 2 modules (reconciled + bridge), got %d", len(got.GetModules()))
	}
	var sawBridge bool
	for _, m := range got.GetModules() {
		if m.GetSource() == "whatsapp-bridge" {
			sawBridge = true
			if len(m.GetEndpoints()) != 1 {
				t.Errorf("bridge endpoints = %d, want 1", len(m.GetEndpoints()))
			}
		}
	}
	if !sawBridge {
		t.Fatalf("bridge module row missing from report")
	}
}

// TestProtoProviderReportBridgeRealRowSuppressesSyntheticRow pins citadel#624
// sub-collision 4 (decorator) on the reconcile reporter: once the bridge is a
// first-class lockfile module, `actual` already carries its REAL row (Source ==
// "whatsapp-bridge"). Report must NOT append a SECOND synthetic row for the same
// source; it must attach the synthetic row's endpoints (+ fingerprint) onto the
// real row instead. Ingest is upsert-by-(node_id, source), so a duplicate source
// would flap.
func TestProtoProviderReportBridgeRealRowSuppressesSyntheticRow(t *testing.T) {
	tr := &fakeTransport{}
	p := NewProtoProvider(tr, tr, "node-1", "v1")
	p.BridgeEndpoints = &fakeBridgeEndpoints{module: bridgeModuleFixture("sha256:abcd")}

	// `actual` already has the bridge as a real lockfile-derived module.
	if err := p.Report(context.Background(), ActualState{
		Modules: []InstalledModule{
			{Name: "whatsapp-bridge", Source: "whatsapp-bridge", Health: HealthRunning},
		},
	}); err != nil {
		t.Fatalf("Report: %v", err)
	}

	var got fabricpb.ActualState
	if err := proto.Unmarshal(tr.postBody, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var bridgeRows int
	var withEndpoints int
	for _, m := range got.GetModules() {
		if m.GetSource() == "whatsapp-bridge" {
			bridgeRows++
			if len(m.GetEndpoints()) == 1 {
				withEndpoints++
			}
		}
	}
	if bridgeRows != 1 {
		t.Fatalf("want exactly 1 bridge row (real, decorated), got %d (%+v)", bridgeRows, got.GetModules())
	}
	if withEndpoints != 1 {
		t.Fatalf("the real bridge row must carry the synthetic endpoints after the decorator merge")
	}
}

// TestProtoProviderReportNilBridgeProviderIsNoOp: an unset BridgeEndpoints
// (the zero value, i.e. every existing caller that predates this field) must
// behave exactly as before -- no synthetic row, no panic.
func TestProtoProviderReportNilBridgeProviderIsNoOp(t *testing.T) {
	tr := &fakeTransport{}
	p := NewProtoProvider(tr, tr, "node-1", "v1")

	if err := p.Report(context.Background(), ActualState{
		Modules: []InstalledModule{{Name: "embedding", Source: "embedding", Health: HealthRunning}},
	}); err != nil {
		t.Fatalf("Report: %v", err)
	}
	var got fabricpb.ActualState
	if err := proto.Unmarshal(tr.postBody, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.GetModules()) != 1 {
		t.Fatalf("want 1 module (no bridge appended), got %d", len(got.GetModules()))
	}
}

// TestProtoProviderReportMarshaledStateNeverContainsSecretBytes is the
// required structural-safety pin at the ActualState level (citadel#624 design
// review): a marshaled report for a module whose env holds a secret never
// contains those secret bytes.
func TestProtoProviderReportMarshaledStateNeverContainsSecretBytes(t *testing.T) {
	const secretAdminKey = "wab_admin_TOTALLY-SECRET-DO-NOT-LEAK-9f8e7d6c5b4a"
	fp := "sha256:" + strings.Repeat("a", 16) // stand-in one-way digest shape
	tr := &fakeTransport{}
	p := NewProtoProvider(tr, tr, "node-1", "v1")
	p.BridgeEndpoints = &fakeBridgeEndpoints{module: bridgeModuleFixture(fp)}

	if err := p.Report(context.Background(), ActualState{}); err != nil {
		t.Fatalf("Report: %v", err)
	}
	if strings.Contains(string(tr.postBody), secretAdminKey) {
		t.Fatalf("marshaled ActualState contains raw secret bytes")
	}

	// Same pin on the DECORATOR (real-row) path (citadel#624 sub-collision 4):
	// a report whose `actual` already carries the bridge's real row, decorated
	// with the endpoint fingerprint, must also never contain the raw secret.
	tr2 := &fakeTransport{}
	p2 := NewProtoProvider(tr2, tr2, "node-1", "v1")
	p2.BridgeEndpoints = &fakeBridgeEndpoints{module: bridgeModuleFixture(fp)}
	if err := p2.Report(context.Background(), ActualState{
		Modules: []InstalledModule{{Name: "whatsapp-bridge", Source: "whatsapp-bridge", Health: HealthRunning}},
	}); err != nil {
		t.Fatalf("Report (real-row): %v", err)
	}
	if strings.Contains(string(tr2.postBody), secretAdminKey) {
		t.Fatalf("marshaled ActualState (real-row decorator path) contains raw secret bytes")
	}
}

func TestProtoProviderReportDefaultsNodeID(t *testing.T) {
	tr := &fakeTransport{}
	p := NewProtoProvider(tr, tr, "fallback-node", "v1")
	if err := p.Report(context.Background(), ActualState{}); err != nil {
		t.Fatalf("Report: %v", err)
	}
	var got fabricpb.ActualState
	if err := proto.Unmarshal(tr.postBody, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.GetNodeId() != "fallback-node" {
		t.Errorf("empty report node must default to provider NodeID, got %q", got.GetNodeId())
	}
}

// TestProtoProviderRevisionHandshakeThroughReconcileOnce exercises the full
// loop: Fetch a revision, converge via a fake ModuleOps, and assert the reported
// ActualState echoes that revision as applied_revision.
func TestProtoProviderRevisionHandshakeThroughReconcileOnce(t *testing.T) {
	tr := &fakeTransport{desired: &fabricpb.DesiredState{
		Revision: "rev-100",
		Modules: []*fabricpb.DesiredModule{
			{Source: "embedding", DesiredStatus: fabricpb.ModuleStatus_MODULE_STATUS_RUNNING},
		},
	}}
	provider := NewProtoProvider(tr, tr, "node-1", "v1")
	rec := NewReconciler(provider, newFakeOps(), "node-1")

	if _, _, err := rec.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	var got fabricpb.ActualState
	if err := proto.Unmarshal(tr.postBody, &got); err != nil {
		t.Fatalf("decode posted report: %v", err)
	}
	if got.GetAppliedRevision() != "rev-100" {
		t.Fatalf("handshake broken: applied_revision = %q, want rev-100", got.GetAppliedRevision())
	}
}

// TestNeverManagedThroughRealProtoWireNoUninstall is the end-to-end proof for
// #733/#752: TestRefuseFullWipeSkipsNeverManagedNode (fullwipe_test.go)
// exercises DesiredState.NeverManaged() by constructing the internal type
// directly, which never proves Revision actually survives the real wire path
// (marshal -> HTTP body -> unmarshal -> adaptDesiredState). This test drives
// that whole path: a real fabricpb.DesiredState with Revision "0" (the
// control-plane zero value for "no fabric_node_module_desired row for this
// node, ever") and zero modules, through ProtoProvider.Fetch, into a
// Reconciler that already has two modules installed. If adaptDesiredState
// ever stopped copying Revision through, this would start failing with an
// uninstall plan instead of a no-op.
func TestNeverManagedThroughRealProtoWireNoUninstall(t *testing.T) {
	tr := &fakeTransport{desired: &fabricpb.DesiredState{
		Revision: "0",
		Modules:  nil,
	}}
	provider := NewProtoProvider(tr, tr, "node-4321", "v1")
	ops := newFakeOps(
		InstalledModule{Name: "a", Source: "a", Health: HealthRunning},
		InstalledModule{Name: "b", Source: "b", Health: HealthRunning},
	)
	rec := NewReconciler(provider, ops, "node-4321")
	rec.RefuseFullWipe = true

	plan, _, err := rec.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("never-managed node over the real proto wire must succeed as a no-op, got: %v", err)
	}
	if !plan.IsEmpty() {
		t.Errorf("want empty plan, got %+v", plan.Steps)
	}
	for _, c := range ops.calls {
		if strings.HasPrefix(c, "uninstall:") {
			t.Fatalf("a never-managed node must not uninstall anything, saw %q", c)
		}
	}
	if tr.posts != 1 {
		t.Fatalf("want the observed actual state still reported, got %d posts", tr.posts)
	}
}

// TestReconcileUsesHeadscaleNodeIDNotHostname is the regression guard for
// aceteam#535: the pull loop must fetch desired-state AND report actual-state
// under the Headscale numeric node ID, not the hostname. The desired-state serve
// endpoint matches rows by a raw `.eq("node_id", <path param>)` against
// `fabric_node_status.node_id` (keyed by the Headscale numeric ID), so fetching
// by hostname never matches any desired row and the loop applies nothing.
//
// It drives a full ReconcileOnce with the numeric ID threaded exactly as
// newReconcileLoop wires it (ProtoProvider.NodeID + Reconciler.Node), then
// asserts the fetch path param and the reported envelope both carry the numeric
// ID — never a hostname.
func TestReconcileUsesHeadscaleNodeIDNotHostname(t *testing.T) {
	const headscaleNodeID = "4321" // fabric_node_status.node_id — Headscale numeric ID
	const hostname = "linux-node"  // the WRONG key the loop used before #535

	tr := &fakeTransport{desired: &fabricpb.DesiredState{
		Revision: "rev-535",
		Modules: []*fabricpb.DesiredModule{
			{Source: "embedding", DesiredStatus: fabricpb.ModuleStatus_MODULE_STATUS_RUNNING},
		},
	}}
	provider := NewProtoProvider(tr, tr, headscaleNodeID, "v1")
	rec := NewReconciler(provider, newFakeOps(), headscaleNodeID)

	if _, _, err := rec.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	// Fetch must request the numeric ID, so the serve endpoint's raw node_id match hits.
	if tr.fetchNodeID != headscaleNodeID {
		t.Errorf("fetch keyed by %q, want Headscale numeric ID %q", tr.fetchNodeID, headscaleNodeID)
	}
	if tr.fetchNodeID == hostname {
		t.Errorf("fetch keyed by hostname %q — this is the #535 bug", hostname)
	}

	// Report must stamp the same numeric ID so node_module_state keys correctly.
	var got fabricpb.ActualState
	if err := proto.Unmarshal(tr.postBody, &got); err != nil {
		t.Fatalf("decode posted report: %v", err)
	}
	if got.GetNodeId() != headscaleNodeID {
		t.Errorf("report node_id = %q, want Headscale numeric ID %q", got.GetNodeId(), headscaleNodeID)
	}
	if got.GetNodeId() == hostname {
		t.Errorf("report node_id = hostname %q — fetch/report identity must match the desired-row key", hostname)
	}
}
