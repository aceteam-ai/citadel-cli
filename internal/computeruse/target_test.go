//go:build !windows

package computeruse

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

var png = append(append([]byte{}, pngMagic...), []byte("fake-image-body")...)

func pinOf(srv *httptest.Server) string {
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func tokenFile(t *testing.T, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// guestServer answers every controller route; hits counts requests it saw and
// auth records the bearer header of the last one.
func guestServer(t *testing.T, artifact bool, hits *atomic.Int32, auth *atomic.Value) *httptest.Server {
	t.Helper()
	sum := sha256.Sum256(png)
	image := map[string]any{"disposition": "inline", "base64": base64.StdEncoding.EncodeToString(png), "decoded_bytes": len(png), "sha256": hex.EncodeToString(sum[:])}
	if artifact {
		image = map[string]any{"disposition": "artifact", "artifact_id": "a1", "decoded_bytes": len(png), "sha256": hex.EncodeToString(sum[:])}
	}
	mux := http.NewServeMux()
	reply := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(v) }
	}
	mux.HandleFunc("/health/ready", reply(map[string]any{"ok": true, "data": map[string]any{"ready": true, "components": []any{}}}))
	mux.HandleFunc("/health", reply(map[string]any{"status": "healthy"}))
	mux.HandleFunc("/screenshot/screen", reply(map[string]any{"data": map[string]any{"displays": []any{map[string]any{"display_id": "d1", "primary": true}}}}))
	mux.HandleFunc("/screenshot/", reply(map[string]any{"data": map[string]any{"state": map[string]any{"image": image}}}))
	mux.HandleFunc("/artifacts/a1", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(png) })
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		auth.Store(r.Header.Get("Authorization"))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func targetFor(t *testing.T, srv *httptest.Server, pin, token string) Target {
	t.Helper()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	return Target{Alias: "g1", Address: host, ComputerPort: p, BrowserPort: p, TerminalPort: p, LeafSPKISHA256: pin, TokenFile: token}
}

func TestCheckSavesScreenshotInlineAndArtifact(t *testing.T) {
	for _, artifact := range []bool{false, true} {
		var hits atomic.Int32
		var auth atomic.Value
		srv := guestServer(t, artifact, &hits, &auth)
		tok := tokenFile(t, 0o600)
		token, err := ReadToken(tok)
		if err != nil || token != "s3cret" {
			t.Fatalf("ReadToken = %q, %v", token, err)
		}
		dest := filepath.Join(t.TempDir(), "shot.png")
		rep := Check(context.Background(), targetFor(t, srv, pinOf(srv), tok), token, dest)
		if !rep.OK() {
			t.Fatalf("artifact=%v report not ok: %+v", artifact, rep)
		}
		got, err := os.ReadFile(dest)
		if err != nil || string(got) != string(png) {
			t.Fatalf("saved screenshot differs: %v", err)
		}
		if info, _ := os.Stat(dest); info.Mode().Perm() != 0o600 {
			t.Fatalf("screenshot mode = %v", info.Mode().Perm())
		}
		if auth.Load() != "Bearer s3cret" {
			t.Fatalf("token not sent after the pin matched: %v", auth.Load())
		}
	}
}

func TestWrongPinIsRefusedBeforeAnyRequest(t *testing.T) {
	var hits atomic.Int32
	var auth atomic.Value
	srv := guestServer(t, false, &hits, &auth)
	wrong := strings.Repeat("0", 64)
	rep := Check(context.Background(), targetFor(t, srv, wrong, tokenFile(t, 0o600)), "s3cret", filepath.Join(t.TempDir(), "s.png"))
	if rep.OK() || rep.Services[0].Err == nil || !strings.Contains(rep.Services[0].Err.Error(), "controller_cert_mismatch") {
		t.Fatalf("expected a certificate mismatch, got %+v", rep)
	}
	if hits.Load() != 0 || auth.Load() != nil {
		t.Fatalf("the server saw %d requests (auth %v); the token must not be sent", hits.Load(), auth.Load())
	}
}

func TestTokenFileMustBePrivate(t *testing.T) {
	if _, err := ReadToken(tokenFile(t, 0o640)); err == nil || !strings.Contains(err.Error(), "group or others") {
		t.Fatalf("group-readable token accepted: %v", err)
	}
	if _, err := ReadToken(tokenFile(t, 0o604)); err == nil {
		t.Fatal("world-readable token accepted")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(tokenFile(t, 0o600), link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(link); err == nil {
		t.Fatal("symlinked token file accepted")
	}
}

func TestPermissionDefaultsOffAndFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := Allowed(dir); err != ErrPermissionOff {
		t.Fatalf("default = %v, want off", err)
	}
	p := config.DefaultPermissions()
	p.ComputerUse = true
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	if err := Allowed(dir); err != nil {
		t.Fatalf("enabled = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "permissions.yaml"), []byte("computer_use: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Allowed(dir); err == nil {
		t.Fatal("a damaged permissions file must read as off")
	}
}

func TestRegistryRoundTripAndStrictness(t *testing.T) {
	dir := t.TempDir()
	r := NewRegistry(dir)
	tg := Target{Alias: "g1", Address: "192.0.2.10", ComputerPort: 8000, BrowserPort: 8001, TerminalPort: 8002,
		LeafSPKISHA256: strings.Repeat("ab", 32), TokenFile: "/run/tok"}
	if err := r.Add(tg); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(tg); err == nil {
		t.Fatal("duplicate alias accepted")
	}
	got, err := r.Get("g1")
	if err != nil || got != tg {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if ts, _ := r.List(); len(ts) != 1 {
		t.Fatalf("List = %v", ts)
	}
	bad := tg
	bad.Alias, bad.ComputerPort = "g2", 8001
	if err := r.Add(bad); err == nil {
		t.Fatal("duplicate ports accepted")
	}
	if _, err := r.Get("../g1"); err == nil {
		t.Fatal("path-like alias accepted")
	}
	path := filepath.Join(dir, "computer-use", "targets", "g1.json")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get("g1"); err == nil {
		t.Fatal("group-readable record accepted")
	}
	if err := r.Remove("g1"); err != nil {
		t.Fatal(err)
	}
}
