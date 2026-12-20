package redisapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const brokerSentinel = "SENTINEL-ENCODED-JIT-CONFIG-91c2"

func TestMintCIRunnerJITContract(t *testing.T) {
	var got CIRunnerMintRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/fabric/nodes/4321/ci-runner/jit" {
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
	resp, err := c.MintCIRunnerJIT(context.Background(), "4321", CIRunnerMintRequest{Slot: "abcd1234", WorkFolder: "/var/lib/citadel-ci/slots/abcd1234/work", OS: "Linux", Arch: "X64"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Slot != "abcd1234" || got.WorkFolder == "" || got.OS != "Linux" || got.Arch != "X64" {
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
	_, err := c.MintCIRunnerJIT(context.Background(), "4321", CIRunnerMintRequest{Slot: "abcd1234"})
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
	if _, err := c.MintCIRunnerJIT(context.Background(), "4321", CIRunnerMintRequest{}); err == nil {
		t.Fatal("a response without a config must fail")
	}
	if _, err := c.MintCIRunnerJIT(context.Background(), "", CIRunnerMintRequest{}); err == nil {
		t.Fatal("an empty node id must fail before any request")
	}
}

func TestReleaseCIRunner(t *testing.T) {
	var body CIRunnerReleaseRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fabric/nodes/4321/ci-runner/release" {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "t"})
	if err := c.ReleaseCIRunner(context.Background(), "4321", CIRunnerReleaseRequest{RunnerID: 77, Reason: "retired_idle"}); err != nil {
		t.Fatal(err)
	}
	if body.RunnerID != 77 || body.Reason != "retired_idle" {
		t.Fatalf("body %+v", body)
	}
}
