package redisapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
)

const brokerSentinel = "SENTINEL-ENCODED-JIT-CONFIG-91c2"

// Source: aceteam-ai/aceteam contracts/ci_runner_v1.json at
// 0f4d1b1aad128380ddc37363befc6cee5982e833. The fixture is copied byte for byte.
func TestCIRunnerSharedContractFixture(t *testing.T) {
	data, err := os.ReadFile("../cirunner/ci_runner_contract_fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		DesiredConfig  map[string]string `json:"desired_config"`
		MintRequest    json.RawMessage   `json:"mint_request"`
		MintResponse   json.RawMessage   `json:"mint_response"`
		ReleaseRequest json.RawMessage   `json:"release_request"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.DesiredConfig) != 2 {
		t.Fatalf("desired config keys: %v", fixture.DesiredConfig)
	}
	var mint CIRunnerMintRequest
	if err := json.Unmarshal(fixture.MintRequest, &mint); err != nil {
		t.Fatal(err)
	}
	var release CIRunnerReleaseRequest
	if err := json.Unmarshal(fixture.ReleaseRequest, &release); err != nil {
		t.Fatal(err)
	}
	var expectedResponse CIRunnerMintResponse
	if err := json.Unmarshal(fixture.MintResponse, &expectedResponse); err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, mint, fixture.MintRequest)
	assertSameJSON(t, release, fixture.ReleaseRequest)
	assertSameJSON(t, expectedResponse, fixture.MintResponse)
	if mint.Repo == "" || mint.Slot == "" || mint.WorkFolder == "" || mint.OS == "" || mint.Arch == "" {
		t.Fatal("fixture mint request incomplete")
	}
	if release.RunnerID == 0 || release.Reason == "" {
		t.Fatal("fixture release request incomplete")
	}
	p, err := cirunner.ParsePolicy(fixture.DesiredConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !p.RunsSlots() || p.Repos[0] != mint.Repo {
		t.Fatal("fixture policy and mint request differ")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case ciRunnerJITPath:
			assertSameJSON(t, body, fixture.MintRequest)
			_, _ = w.Write(fixture.MintResponse)
		case ciRunnerReleasePath:
			assertSameJSON(t, body, fixture.ReleaseRequest)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected broker path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "device-token"})
	gotResponse, err := c.MintCIRunnerJIT(context.Background(), mint)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, gotResponse, fixture.MintResponse)
	if err := c.ReleaseCIRunner(context.Background(), release); err != nil {
		t.Fatal(err)
	}
}

func assertSameJSON(t *testing.T, got any, want []byte) {
	t.Helper()
	var gotBytes []byte
	if b, ok := got.([]byte); ok {
		gotBytes = b
	} else {
		var err error
		gotBytes, err = json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(gotBytes, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("JSON contract mismatch: got %s, want %s", gotBytes, want)
	}
}

func TestMintCIRunnerJITContract(t *testing.T) {
	var got CIRunnerMintRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/fabric/ci-runner/jit-config" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer device-token" {
			t.Error("missing device auth")
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		fmt.Fprintf(w, `{"runner_id":77,"runner_name":"citadel-4321-abcd1234","labels":["arc-runner-set","site-home","citadel"],"encoded_jit_config":%q}`, brokerSentinel)
	}))
	defer srv.Close()
	var mu sync.Mutex
	var logs strings.Builder
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "device-token", DebugFunc: func(f string, a ...any) {
		mu.Lock()
		fmt.Fprintf(&logs, f+"\n", a...)
		mu.Unlock()
	}})
	resp, err := c.MintCIRunnerJIT(context.Background(), CIRunnerMintRequest{Repo: "example/project", Slot: "abcd1234", WorkFolder: "/var/lib/citadel-ci/slots/abcd1234/work", OS: "Linux", Arch: "X64"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo != "example/project" || got.Slot != "abcd1234" || got.WorkFolder == "" || got.OS != "Linux" || got.Arch != "X64" {
		t.Fatalf("request body: %+v", got)
	}
	if resp.RunnerID != 77 || resp.RunnerName != "citadel-4321-abcd1234" || len(resp.Labels) != 3 || resp.EncodedJITConfig != brokerSentinel {
		t.Fatalf("response: %+v", resp)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(logs.String(), brokerSentinel) {
		t.Fatal("the runner config reached the debug log")
	}
}

func TestMintCIRunnerJITErrorsNeverEchoBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":"node has no ci-runner policy","encoded_jit_config":%q}`, brokerSentinel)
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "t"})
	_, err := c.MintCIRunnerJIT(context.Background(), CIRunnerMintRequest{Repo: "example/project", Slot: "abcd1234", WorkFolder: "/tmp/work", OS: "Linux", Arch: "X64"})
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "no ci-runner policy") {
		t.Fatalf("error: %v", err)
	}
	if strings.Contains(err.Error(), brokerSentinel) {
		t.Fatal("an error echoed the response body")
	}
}

func TestMintCIRunnerJITRejectsIncomplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"runner_id":1,"runner_name":"x"}`)
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "t"})
	if _, err := c.MintCIRunnerJIT(context.Background(), CIRunnerMintRequest{Repo: "example/project", Slot: "abcd1234", WorkFolder: "/tmp/work", OS: "Linux", Arch: "X64"}); err == nil {
		t.Fatal("a response without a config must fail")
	}
	if _, err := c.MintCIRunnerJIT(context.Background(), CIRunnerMintRequest{}); err == nil {
		t.Fatal("an incomplete mint request must fail before any request")
	}
}

func TestReleaseCIRunner(t *testing.T) {
	var body CIRunnerReleaseRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fabric/ci-runner/release" {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "t"})
	if err := c.ReleaseCIRunner(context.Background(), CIRunnerReleaseRequest{RunnerID: 77, Reason: "retired_idle"}); err != nil {
		t.Fatal(err)
	}
	if body.RunnerID != 77 || body.Reason != "retired_idle" {
		t.Fatalf("body %+v", body)
	}
}
