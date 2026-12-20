package redisapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
)

const brokerSentinel = "SENTINEL-ENCODED-JIT-CONFIG-91c2"

// The platform broker consumes the same public fixture so paths, payloads,
// and the versioned policy cannot drift independently.
func TestCIRunnerSharedContractFixture(t *testing.T) {
	data, err := os.ReadFile("../cirunner/ci_runner_contract_fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		PolicyVersion  string                 `json:"policy_version"`
		Policy         json.RawMessage        `json:"policy"`
		MintPath       string                 `json:"mint_path"`
		MintRequest    CIRunnerMintRequest    `json:"mint_request"`
		ReleasePath    string                 `json:"release_path"`
		ReleaseRequest CIRunnerReleaseRequest `json:"release_request"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.MintPath != ciRunnerJITPath || fixture.ReleasePath != ciRunnerReleasePath {
		t.Fatal("broker routes drifted from fixture")
	}
	if fixture.MintRequest.Repo == "" || fixture.MintRequest.Slot == "" || fixture.MintRequest.WorkFolder == "" || fixture.MintRequest.OS == "" || fixture.MintRequest.Arch == "" {
		t.Fatal("fixture mint request incomplete")
	}
	if fixture.ReleaseRequest.RunnerID == 0 || fixture.ReleaseRequest.Reason == "" {
		t.Fatal("fixture release request incomplete")
	}
	p, err := cirunner.ParsePolicy(map[string]string{"policy_version": fixture.PolicyVersion, "policy": string(fixture.Policy)})
	if err != nil {
		t.Fatal(err)
	}
	if !p.RunsSlots() || p.Repos[0] != fixture.MintRequest.Repo {
		t.Fatal("fixture policy and mint request differ")
	}
	wantMint, _ := json.Marshal(fixture.MintRequest)
	wantRelease, _ := json.Marshal(fixture.ReleaseRequest)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case fixture.MintPath:
			if !bytes.Equal(body, wantMint) {
				t.Errorf("mint body %s", body)
			}
			fmt.Fprint(w, `{"runner_id":77,"runner_name":"test-runner","labels":["arc-runner-set"],"encoded_jit_config":"fixture-secret"}`)
		case fixture.ReleasePath:
			if !bytes.Equal(body, wantRelease) {
				t.Errorf("release body %s", body)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected broker path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "device-token"})
	if _, err := c.MintCIRunnerJIT(context.Background(), fixture.MintRequest); err != nil {
		t.Fatal(err)
	}
	if err := c.ReleaseCIRunner(context.Background(), fixture.ReleaseRequest); err != nil {
		t.Fatal(err)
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
