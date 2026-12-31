package worker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
)

const testDatasetSecret = "sig=SENTINEL-presigned-credential"

// testDatasetFetcher reaches an httptest TLS server on loopback. Only the
// loopback block is relaxed; every other non-public address is still refused.
func testDatasetFetcher(t *testing.T, srv *httptest.Server) *fineTuneDatasetFetcher {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	f := defaultFineTuneDatasetFetcher()
	prod := f.blocked
	f.blocked = func(a netip.Addr) bool { return !a.IsLoopback() && prod(a) }
	f.tlsConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return f
}

func datasetServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/train.jsonl", http.StatusFound)
			return
		}
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFineTuneDatasetURLDownloadsTrainsAndRemovesStagedFile(t *testing.T) {
	srv := datasetServer(t, "{\"text\":\"a\"}\n\n{\"text\":\"b\"}\n")
	cfg, job, control, reservation := fineTuneFixture(t)
	cfg.DatasetDir = filepath.Join(t.TempDir(), "datasets")
	cfg.datasetFetcher = testDatasetFetcher(t, srv)
	delete(job.Payload, "dataset_node_path")
	delete(job.Payload, "dataset_node_id")
	job.Payload["dataset_url"] = srv.URL + "/train.jsonl?" + testDatasetSecret
	var seen string
	cfg.Run = func(_ context.Context, s FineTuneSpec, _ func(map[string]any) error) error {
		data, err := os.ReadFile(s.DatasetPath)
		if err != nil {
			return err
		}
		seen = string(data)
		encoded, _ := json.Marshal(s)
		if strings.Contains(string(encoded), "SENTINEL") {
			t.Error("spec sent to the training container carries the dataset URL")
		}
		if reservation.reserve != 1 {
			t.Error("training started without a reservation")
		}
		return nil
	}
	res, _ := NewFineTuneHandler(cfg).Execute(context.Background(), job, &MockStreamWriter{})
	if res.Status != JobStatusSuccess {
		t.Fatalf("status = %q (%v), want success", res.Status, res.Error)
	}
	if !strings.Contains(seen, "\"b\"") {
		t.Fatalf("trainer saw %q, want the downloaded dataset", seen)
	}
	entries, _ := os.ReadDir(cfg.DatasetDir)
	if len(entries) != 0 {
		t.Fatalf("staged dataset not removed: %v", entries)
	}
	for _, u := range control.updates {
		encoded, _ := json.Marshal(u)
		if strings.Contains(string(encoded), "SENTINEL") {
			t.Fatal("status hash carries the dataset URL")
		}
	}
}

func TestFineTuneDatasetURLFailuresNeverReserveOrLeak(t *testing.T) {
	cases := []struct {
		name, body, path string
		max              int64
		dir              bool
		want             string
	}{
		{name: "not JSON", body: "hello\n", path: "/train.jsonl", want: "not a JSON object"},
		{name: "array line", body: "[1,2]\n", path: "/train.jsonl", want: "not a JSON object"},
		{name: "two objects on a line", body: "{} {}\n", path: "/train.jsonl", want: "not a JSON object"},
		{name: "empty", body: "\n\n", path: "/train.jsonl", want: "no records"},
		{name: "invalid utf8", body: "{\"t\":\"\xff\"}\n", path: "/train.jsonl", want: "UTF-8"},
		{name: "over size", body: "{\"text\":\"0123456789\"}\n", path: "/train.jsonl", max: 8, want: "limit"},
		{name: "redirect", body: "{}\n", path: "/redirect", want: "redirects are refused"},
		{name: "http error", body: "{}\n", path: "/missing", want: "HTTP 404"},
		{name: "no staging dir", body: "{}\n", path: "/train.jsonl", dir: true, want: "staging is not configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := datasetServer(t, tc.body)
			cfg, job, control, reservation := fineTuneFixture(t)
			cfg.DatasetDir = filepath.Join(t.TempDir(), "datasets")
			if tc.dir {
				cfg.DatasetDir = ""
			}
			cfg.datasetFetcher = testDatasetFetcher(t, srv)
			if tc.max > 0 {
				cfg.datasetFetcher.maxBytes = tc.max
			}
			delete(job.Payload, "dataset_node_path")
			job.Payload["dataset_url"] = srv.URL + tc.path + "?" + testDatasetSecret
			cfg.Run = func(context.Context, FineTuneSpec, func(map[string]any) error) error {
				t.Error("training ran on a refused dataset")
				return nil
			}
			res, _ := NewFineTuneHandler(cfg).Execute(context.Background(), job, &MockStreamWriter{})
			if res.Status != JobStatusTerminalFailure {
				t.Fatalf("status = %q, want terminal failure", res.Status)
			}
			if res.Error == nil || !strings.Contains(res.Error.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", res.Error, tc.want)
			}
			if strings.Contains(res.Error.Error(), "SENTINEL") {
				t.Fatalf("error leaks the dataset URL: %v", res.Error)
			}
			for _, u := range control.updates {
				encoded, _ := json.Marshal(u)
				if strings.Contains(string(encoded), "SENTINEL") {
					t.Fatal("status hash carries the dataset URL")
				}
			}
			if reservation.reserve != 0 {
				t.Fatal("a refused download reached GPU reservation")
			}
			if cfg.DatasetDir != "" {
				entries, _ := os.ReadDir(cfg.DatasetDir)
				if len(entries) != 0 {
					t.Fatalf("partial dataset left behind: %v", entries)
				}
			}
		})
	}
}

func TestFineTuneDatasetFetcherRefusesNonPublicAddresses(t *testing.T) {
	f := defaultFineTuneDatasetFetcher()
	f.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("10.0.0.5")}, nil
	}
	if _, err := f.dial(context.Background(), "tcp", "data.example:443"); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("mixed public/private answer: err = %v, want refusal", err)
	}
	for _, literal := range []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:443", "[::ffff:10.0.0.1]:443"} {
		if _, err := f.dial(context.Background(), "tcp", literal); err == nil {
			t.Fatalf("%s: dial allowed", literal)
		}
	}
	// The real loopback server is refused under the production policy too.
	srv := datasetServer(t, "{}\n")
	prod := testDatasetFetcher(t, srv)
	prod.blocked = defaultFineTuneDatasetFetcher().blocked
	if _, err := prod.Fetch(context.Background(), srv.URL+"/train.jsonl", t.TempDir(), "job-1"); err == nil {
		t.Fatal("production policy fetched from loopback")
	}
}

func TestFineTuneDatasetURLShapeChecks(t *testing.T) {
	for _, raw := range []string{"http://h/x", "https://user:pw@h/x", "ftp://h/x", "https:///x", "file:///etc/passwd", ""} {
		if _, err := checkFineTuneDatasetURL(raw); err == nil {
			t.Fatalf("%q accepted", raw)
		}
	}
	if _, err := checkFineTuneDatasetURL("https://data.example/a.jsonl?" + testDatasetSecret); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fineTuneDatasetSource(map[string]any{"dataset_url": 7}); err == nil {
		t.Fatal("non-string dataset_url accepted")
	}
}

func TestFineTuneDatasetURLDemandCancelsDownloadWithoutReservation(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	cfg, job, _, reservation := fineTuneFixture(t)
	cfg.DatasetDir = filepath.Join(t.TempDir(), "datasets")
	cfg.datasetFetcher = testDatasetFetcher(t, srv)
	delete(job.Payload, "dataset_node_path")
	job.Payload["dataset_url"] = srv.URL + "/train.jsonl"
	h := NewFineTuneHandler(cfg)
	h.MarkPendingFineTune(job.ID)
	done := make(chan *JobResult, 1)
	go func() {
		res, _ := h.Execute(context.Background(), job, &MockStreamWriter{})
		done <- res
	}()
	<-started
	if err := h.YieldToDemand(); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.Status != JobStatusCancelled {
		t.Fatalf("status = %q (%v), want cancelled", res.Status, res.Error)
	}
	if reservation.reserve != 0 {
		t.Fatal("a cancelled download reached GPU reservation")
	}
}

func TestDatasetURLIsDroppedFromRetainedPayloads(t *testing.T) {
	payload := map[string]any{"dataset_url": "https://data.example/a?" + testDatasetSecret, "model": "Qwen/Qwen3-8B"}
	if !jobprivacy.HasPasscode(payload) {
		t.Fatal("dataset_url not classified as a secret field")
	}
	retained := jobprivacy.WithoutPasscode(payload)
	if _, ok := retained["dataset_url"]; ok {
		t.Fatal("dataset_url retained")
	}
	if retained["model"] != "Qwen/Qwen3-8B" {
		t.Fatal("other fields dropped")
	}
}
