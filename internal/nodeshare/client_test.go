package nodeshare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	fixtureNodeID = "fixture-mesh-node"
	fixtureOrgA   = "11111111-1111-4111-8111-111111111111"
	fixtureOrgB   = "22222222-2222-4222-8222-222222222222"
	fixtureOrgC   = "33333333-3333-4333-8333-333333333333"
)

type fakeSharingServer struct {
	t          *testing.T
	srv        *httptest.Server
	shared     []string
	orgs       map[string]string
	getStatus  int
	putStatus  int
	putBody    []byte
	putError   string
	getError   string
	getCalls   int
	putCalls   int
	lastMethod string
	lastPath   string
}

func newFakeSharingServer(t *testing.T) *fakeSharingServer {
	t.Helper()
	f := &fakeSharingServer{
		t:      t,
		orgs:   map[string]string{fixtureOrgA: "Alpha", fixtureOrgB: "Beta"},
		shared: []string{fixtureOrgA},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.lastMethod, f.lastPath = r.Method, r.URL.Path
		if r.URL.Path != "/api/fabric/nodes/"+fixtureNodeID+"/sharing" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			f.getCalls++
			if f.getStatus != 0 {
				w.WriteHeader(f.getStatus)
				msg := f.getError
				if msg == "" {
					msg = "server refused"
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
				return
			}
			orgs := make([]Org, 0, len(f.shared))
			for _, id := range f.shared {
				orgs = append(orgs, Org{ID: id, Name: f.orgs[id]})
			}
			_ = json.NewEncoder(w).Encode(Sharing{
				NodeID:           fixtureNodeID,
				SharedWithOrgIDs: append([]string(nil), f.shared...),
				SharedWithOrgs:   orgs,
			})
		case http.MethodPut:
			f.putCalls++
			f.putBody, _ = io.ReadAll(r.Body)
			var body map[string]json.RawMessage
			if err := json.Unmarshal(f.putBody, &body); err != nil {
				http.Error(w, `{"error":"invalid json"}`, http.StatusBadRequest)
				return
			}
			raw, ok := body["shared_with_org_ids"]
			if !ok {
				http.Error(w, `{"error":"shared_with_org_ids is required"}`, http.StatusBadRequest)
				return
			}
			var ids []string
			if err := json.Unmarshal(raw, &ids); err != nil {
				http.Error(w, `{"error":"shared_with_org_ids must be a list"}`, http.StatusBadRequest)
				return
			}
			if f.putStatus != 0 {
				w.WriteHeader(f.putStatus)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": f.putError})
				return
			}
			f.shared = append([]string(nil), ids...)
			_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
		default:
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSharingServer) client() *Client {
	return NewClient(f.srv.URL, "user-fixture-key")
}

func TestGetDecodesRealShape(t *testing.T) {
	f := newFakeSharingServer(t)
	got, err := f.client().Get(context.Background(), fixtureNodeID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.NodeID != fixtureNodeID || len(got.SharedWithOrgIDs) != 1 || got.SharedWithOrgIDs[0] != fixtureOrgA {
		t.Fatalf("unexpected sharing: %+v", got)
	}
	if len(got.SharedWithOrgs) != 1 || got.SharedWithOrgs[0].Name != "Alpha" {
		t.Fatalf("shared org names: %+v", got.SharedWithOrgs)
	}
	if names := OrgNames(got); len(names) != 1 || names[0] != "Alpha" {
		t.Fatalf("OrgNames = %v, want [Alpha]", names)
	}
}

func TestPutSendsFullReplacementAndDoesNotDecodeBody(t *testing.T) {
	f := newFakeSharingServer(t)
	if err := f.client().Put(context.Background(), fixtureNodeID, []string{fixtureOrgA, fixtureOrgB}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if f.putCalls != 1 {
		t.Fatalf("put calls = %d", f.putCalls)
	}
	var body map[string][]string
	if err := json.Unmarshal(f.putBody, &body); err != nil {
		t.Fatalf("fake server observed malformed body: %v", err)
	}
	if got := body["shared_with_org_ids"]; len(got) != 2 || got[0] != fixtureOrgA || got[1] != fixtureOrgB {
		t.Fatalf("shared_with_org_ids = %v", got)
	}
}

func TestNotFoundProducesActionableOwningOrgMessage(t *testing.T) {
	f := newFakeSharingServer(t)
	f.getStatus = http.StatusNotFound
	f.getError = "Node not found"
	_, err := f.client().Get(context.Background(), fixtureNodeID)
	if !IsNotFound(err) {
		t.Fatalf("expected not-found error, got %v", err)
	}
	got := NotFoundMessage(err)
	if !strings.Contains(got, "not acting in the owning organization") {
		t.Fatalf("message = %q, want owning-organization guidance", got)
	}
	if strings.Contains(got, "\n") || strings.Contains(got, "\r") {
		t.Fatalf("message must stay one line: %q", got)
	}
}

func TestGetForbiddenShowsServerErrorNotHPC(t *testing.T) {
	f := newFakeSharingServer(t)
	f.getStatus = http.StatusForbidden
	f.getError = "not allowed to read this node"
	_, err := f.client().Get(context.Background(), fixtureNodeID)
	if err == nil {
		t.Fatal("expected error")
	}
	if IsHPCNotShareable(err) {
		t.Fatalf("GET 403 must not become the HPC message: %v", err)
	}
	if !strings.Contains(err.Error(), "not allowed to read this node") {
		t.Fatalf("error = %v, want server text", err)
	}
}

func TestPutForbiddenNonHPCPreservesServerError(t *testing.T) {
	f := newFakeSharingServer(t)
	f.putStatus = http.StatusForbidden
	f.putError = "owner or admin required"
	err := f.client().Put(context.Background(), fixtureNodeID, []string{fixtureOrgB})
	if err == nil {
		t.Fatal("expected error")
	}
	if IsHPCNotShareable(err) {
		t.Fatalf("non-HPC 403 must not use the HPC explanation: %v", err)
	}
	if !strings.Contains(err.Error(), "owner or admin required") {
		t.Fatalf("error = %v, want server text", err)
	}
}

func TestPutForbiddenHPCUsesHPCMessage(t *testing.T) {
	f := newFakeSharingServer(t)
	f.putStatus = http.StatusForbidden
	f.putError = "HPC allocation nodes cannot be shared"
	err := f.client().Put(context.Background(), fixtureNodeID, []string{fixtureOrgB})
	if !IsHPCNotShareable(err) {
		t.Fatalf("expected HPC refusal, got %v", err)
	}
	if !strings.Contains(err.Error(), "HPC allocation node") {
		t.Fatalf("message = %v", err)
	}
}

func TestServerErrorIsBoundedAndSanitised(t *testing.T) {
	f := newFakeSharingServer(t)
	f.getStatus = http.StatusInternalServerError
	f.getError = "boom\nwith\rcontrol\x00bytes " + strings.Repeat("x", maxErrorBody*2)
	_, err := f.client().Get(context.Background(), fixtureNodeID)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\n\r\x00") {
		t.Fatalf("message retained control bytes: %q", msg)
	}
	if len(msg) > maxErrorBody+128 {
		t.Fatalf("message is not bounded: %d bytes", len(msg))
	}
}

func TestServiceAddRemoveRereadsResult(t *testing.T) {
	f := newFakeSharingServer(t)
	svc := NewService(f.client(), fixtureNodeID)

	added, err := svc.Add(context.Background(), fixtureOrgB)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if names := OrgNames(added); len(names) != 2 || names[1] != "Beta" {
		t.Fatalf("after Add names = %v", names)
	}
	if f.getCalls < 2 || f.putCalls != 1 {
		t.Fatalf("expected GET-PUT-GET, got get=%d put=%d", f.getCalls, f.putCalls)
	}

	removed, err := svc.Remove(context.Background(), fixtureOrgA)
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if names := OrgNames(removed); len(names) != 1 || names[0] != "Beta" {
		t.Fatalf("after Remove names = %v", names)
	}
	if f.getCalls < 4 || f.putCalls != 2 {
		t.Fatalf("expected re-read after remove, got get=%d put=%d", f.getCalls, f.putCalls)
	}
}

func TestServiceRejectsNonUUIDOrg(t *testing.T) {
	f := newFakeSharingServer(t)
	svc := NewService(f.client(), fixtureNodeID)
	if _, err := svc.Add(context.Background(), "work-org"); err == nil {
		t.Fatal("expected non-uuid rejection")
	}
	if f.putCalls != 0 {
		t.Fatalf("non-uuid must not reach the server, put=%d", f.putCalls)
	}
}

func TestEmptyNodeIDFailsBeforeRequest(t *testing.T) {
	f := newFakeSharingServer(t)
	_, err := f.client().Get(context.Background(), "")
	if err == nil || f.getCalls != 0 {
		t.Fatalf("empty node id err=%v get=%d", err, f.getCalls)
	}
}

func TestNoTokenFailsBeforeRequest(t *testing.T) {
	f := newFakeSharingServer(t)
	_, err := NewClient(f.srv.URL, "").Get(context.Background(), fixtureNodeID)
	if err == nil || !strings.Contains(err.Error(), ErrNoUserCredential) {
		t.Fatalf("missing credential err = %v", err)
	}
	if f.getCalls != 0 {
		t.Fatalf("missing credential must not reach the server")
	}
}

func TestListOrganizationsDecodesOneShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/organizations" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer user-fixture-key" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"organizations": []Organization{{ID: fixtureOrgA, Name: "Alpha"}, {ID: fixtureOrgB, Name: "Beta"}},
		})
	}))
	defer srv.Close()

	orgs, err := NewClient(srv.URL, "user-fixture-key").ListOrganizations(context.Background())
	if err != nil {
		t.Fatalf("ListOrganizations: %v", err)
	}
	if len(orgs) != 2 || orgs[1].Name != "Beta" {
		t.Fatalf("orgs = %+v", orgs)
	}
}

func TestListOrganizationsRefusalIsPlainError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"API keys are not accepted here"}`, http.StatusForbidden)
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL, "user-fixture-key").ListOrganizations(context.Background())
	if err == nil || !strings.Contains(err.Error(), "API keys are not accepted here") {
		t.Fatalf("err = %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("expected APIError 403, got %v", err)
	}
}

func TestGetForbiddenWithHPCTextIsNotMappedAsHPCWrite(t *testing.T) {
	// A GET 403 is a read authorization failure even if the text mentions HPC;
	// only a PUT refusal is the "cannot be shared" case.
	f := newFakeSharingServer(t)
	f.getStatus = http.StatusForbidden
	f.getError = "HPC access is managed elsewhere"
	_, err := f.client().Get(context.Background(), fixtureNodeID)
	if err == nil {
		t.Fatal("expected error")
	}
	if IsHPCNotShareable(err) {
		t.Fatalf("GET 403 must not be mapped to the PUT HPC message: %v", err)
	}
}

func TestPutEmptyReplacementSendsArrayNotNull(t *testing.T) {
	f := newFakeSharingServer(t)
	if err := f.client().Put(context.Background(), fixtureNodeID, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(f.putBody, &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	raw := string(body["shared_with_org_ids"])
	if raw != "[]" {
		t.Fatalf("shared_with_org_ids = %s, want [] (full replacement, not null)", raw)
	}
}

func putIDs(t *testing.T, f *fakeSharingServer) []string {
	t.Helper()
	var body struct {
		IDs []string `json:"shared_with_org_ids"`
	}
	if err := json.Unmarshal(f.putBody, &body); err != nil {
		t.Fatalf("decode PUT body %q: %v", f.putBody, err)
	}
	return body.IDs
}

var nonCanonicalForms = map[string]func(string) string{
	"uppercase": strings.ToUpper,
	"braces":    func(id string) string { return "{" + id + "}" },
	"urn":       func(id string) string { return "urn:uuid:" + id },
	"padded":    func(id string) string { return "  " + strings.ToUpper(id) + "\t" },
}

func TestServiceRemoveAcceptsNonCanonicalForms(t *testing.T) {
	for name, form := range nonCanonicalForms {
		t.Run(name, func(t *testing.T) {
			f := newFakeSharingServer(t)
			f.shared = []string{fixtureOrgA, fixtureOrgB}
			svc := NewService(f.client(), fixtureNodeID)
			if _, err := svc.Remove(context.Background(), form(fixtureOrgA)); err != nil {
				t.Fatalf("Remove(%q): %v", form(fixtureOrgA), err)
			}
			if f.putCalls != 1 {
				t.Fatalf("put calls = %d, want 1", f.putCalls)
			}
			if got := putIDs(t, f); len(got) != 1 || got[0] != fixtureOrgB {
				t.Fatalf("PUT ids = %v, want only %s", got, fixtureOrgB)
			}
		})
	}
}

func TestServiceRemoveMatchesUppercaseServerID(t *testing.T) {
	f := newFakeSharingServer(t)
	f.shared = []string{strings.ToUpper(fixtureOrgA), fixtureOrgB}
	svc := NewService(f.client(), fixtureNodeID)
	if _, err := svc.Remove(context.Background(), fixtureOrgA); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := putIDs(t, f); len(got) != 1 || got[0] != fixtureOrgB {
		t.Fatalf("PUT ids = %v, want only %s", got, fixtureOrgB)
	}
}

func TestServiceRemoveNotSharedFailsWithoutWrite(t *testing.T) {
	f := newFakeSharingServer(t)
	svc := NewService(f.client(), fixtureNodeID)
	_, err := svc.Remove(context.Background(), fixtureOrgC)
	if !errors.Is(err, ErrNotShared) {
		t.Fatalf("Remove of a non-shared org err = %v, want ErrNotShared", err)
	}
	if !strings.Contains(err.Error(), fixtureOrgC) {
		t.Fatalf("error %q does not name the org id", err)
	}
	if f.putCalls != 0 {
		t.Fatalf("non-shared remove must not write, put=%d", f.putCalls)
	}
}

func TestServiceAddSendsCanonicalIDOnce(t *testing.T) {
	for name, form := range nonCanonicalForms {
		t.Run(name, func(t *testing.T) {
			f := newFakeSharingServer(t)
			svc := NewService(f.client(), fixtureNodeID)
			if _, err := svc.Add(context.Background(), form(fixtureOrgB)); err != nil {
				t.Fatalf("Add(%q): %v", form(fixtureOrgB), err)
			}
			got := putIDs(t, f)
			if len(got) != 2 || got[0] != fixtureOrgA || got[1] != fixtureOrgB {
				t.Fatalf("PUT ids = %v, want [%s %s]", got, fixtureOrgA, fixtureOrgB)
			}
		})
	}
}

func TestServiceAddAlreadySharedInOtherFormDoesNotDuplicate(t *testing.T) {
	for name, form := range nonCanonicalForms {
		t.Run(name, func(t *testing.T) {
			f := newFakeSharingServer(t)
			svc := NewService(f.client(), fixtureNodeID)
			sharing, err := svc.Add(context.Background(), form(fixtureOrgA))
			if err != nil {
				t.Fatalf("Add(%q): %v", form(fixtureOrgA), err)
			}
			if f.putCalls != 0 {
				t.Fatalf("already-shared add wrote %q", f.putBody)
			}
			if len(sharing.SharedWithOrgIDs) != 1 || sharing.SharedWithOrgIDs[0] != fixtureOrgA {
				t.Fatalf("shared ids = %v", sharing.SharedWithOrgIDs)
			}
		})
	}
}

func TestServiceWriteKeepsUnparseableServerIDs(t *testing.T) {
	f := newFakeSharingServer(t)
	f.shared = []string{"legacy-org", fixtureOrgA}
	svc := NewService(f.client(), fixtureNodeID)
	if _, err := svc.Remove(context.Background(), fixtureOrgA); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := putIDs(t, f); len(got) != 1 || got[0] != "legacy-org" {
		t.Fatalf("PUT ids = %v, want the unparseable id kept", got)
	}
}

func TestOrgNamesStripsControlBytes(t *testing.T) {
	names := OrgNames(&Sharing{
		SharedWithOrgIDs: []string{fixtureOrgA},
		SharedWithOrgs:   []Org{{ID: strings.ToUpper(fixtureOrgA), Name: "Evil\x1b]0;pwned\x07\u009b2J Org"}},
	})
	if len(names) != 1 || strings.ContainsAny(names[0], "\x1b\x07\u009b") || !strings.HasPrefix(names[0], "Evil") {
		t.Fatalf("names = %q", names)
	}
}
