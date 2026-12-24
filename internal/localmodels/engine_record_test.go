package localmodels

import (
	"context"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func engineStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "models")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeEngineKey(t *testing.T, dir string) (string, string) {
	t.Helper()
	key := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	path := filepath.Join(dir, engineKeyPrefix+"test")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := platform.SecurePrivateFile(path); err != nil {
		t.Fatal(err)
	}
	return path, key
}

func TestEngineModelAlias(t *testing.T) {
	cases := map[string]string{
		`C:\models\Qwen4-35B-A3B-UD-Q4_K_M-00001-of-00002.gguf`: "Qwen4-35B-A3B-UD-Q4_K_M-00001-of-00002",
		"/home/user/models/model.GGUF":                          "model",
		`C:\models\bad name.gguf`:                               "local-model",
		`C:\models\a,b.gguf`:                                    "local-model",
		`C:\models\.gguf`:                                       "local-model",
	}
	for in, want := range cases {
		if got := EngineModelAlias(in); got != want {
			t.Errorf("EngineModelAlias(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEngineRecordRoundTripAndScopedRemoval(t *testing.T) {
	dir := engineStateDir(t)
	if _, ok, err := ReadEngineRecord(dir); err != nil || ok {
		t.Fatalf("empty dir: ok=%v err=%v", ok, err)
	}
	keyPath, _ := writeEngineKey(t, dir)
	record := EngineRecord{Port: 41000, KeyFile: keyPath, Model: "model"}
	if err := WriteEngineRecord(dir, record); err != nil {
		t.Fatal(err)
	}
	if err := platform.ValidatePrivateFile(filepath.Join(dir, engineRecordName)); err != nil {
		t.Fatalf("record is not owner-only: %v", err)
	}
	got, ok, err := ReadEngineRecord(dir)
	if err != nil || !ok || got != record {
		t.Fatalf("ReadEngineRecord = %+v %v %v", got, ok, err)
	}
	other := record
	other.Port = 41001
	if err := RemoveEngineRecord(dir, other); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ReadEngineRecord(dir); !ok {
		t.Fatal("removal by another run deleted this run's record")
	}
	if err := RemoveEngineRecord(dir, record); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ReadEngineRecord(dir); ok {
		t.Fatal("record still present after its own removal")
	}
}

func TestEngineRecordRefusesKeyOutsideStateDir(t *testing.T) {
	dir := engineStateDir(t)
	outside := filepath.Join(t.TempDir(), engineKeyPrefix+"x")
	for _, record := range []EngineRecord{
		{Port: 41000, KeyFile: outside, Model: "model"},
		{Port: 41000, KeyFile: filepath.Join(dir, "secret.txt"), Model: "model"},
		{Port: 41000, KeyFile: engineKeyPrefix + "relative", Model: "model"},
		{Port: 0, KeyFile: filepath.Join(dir, engineKeyPrefix+"x"), Model: "model"},
		{Port: 41000, KeyFile: filepath.Join(dir, engineKeyPrefix+"x"), Model: "bad model"},
	} {
		if err := WriteEngineRecord(dir, record); err == nil {
			t.Errorf("WriteEngineRecord(%+v) succeeded", record)
		}
	}
	// A hand-written record is checked on read too.
	data := `{"port":41000,"key_file":"` + strings.ReplaceAll(outside, `\`, `\\`) + `","model":"model"}`
	path := filepath.Join(dir, engineRecordName)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := platform.SecurePrivateFile(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadEngineRecord(dir); err == nil {
		t.Fatal("ReadEngineRecord accepted a key outside the state directory")
	}
}

func TestEngineRecordRejectsUnknownFields(t *testing.T) {
	dir := engineStateDir(t)
	keyPath, _ := writeEngineKey(t, dir)
	data := `{"port":41000,"key_file":"` + strings.ReplaceAll(keyPath, `\`, `\\`) + `","model":"model","key":"x"}`
	path := filepath.Join(dir, engineRecordName)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := platform.SecurePrivateFile(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadEngineRecord(dir); err == nil {
		t.Fatal("ReadEngineRecord accepted an unknown field")
	}
}

// fakeNativeEngine serves /v1/models and /v1/chat/completions on a loopback
// port, requiring the bearer key like llama-server with --api-key-file.
func fakeNativeEngine(t *testing.T, key, model string) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"`+model+`"}]}`)
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return listener.Addr().(*net.TCPAddr).Port
}

func TestConnectNativeEngineAuthenticatesAndChats(t *testing.T) {
	dir := engineStateDir(t)
	keyPath, key := writeEngineKey(t, dir)
	port := fakeNativeEngine(t, key, "model")
	if err := WriteEngineRecord(dir, EngineRecord{Port: port, KeyFile: keyPath, Model: "model"}); err != nil {
		t.Fatal(err)
	}
	engine, err := ConnectNativeEngine(context.Background(), dir)
	if err != nil || engine == nil {
		t.Fatalf("ConnectNativeEngine = %v, %v", engine, err)
	}
	if engine.Port != port || engine.Model != "model" {
		t.Fatalf("engine = %+v", engine)
	}
	resp, err := engine.ChatCompletion(context.Background(), []byte(`{"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status %d", resp.StatusCode)
	}
}

func TestConnectNativeEngineTreatsStaleRecordAsAbsent(t *testing.T) {
	dir := engineStateDir(t)
	keyPath, key := writeEngineKey(t, dir)

	// Another listener on the recorded port that does not know the key.
	port := fakeNativeEngine(t, "someone-else", "model")
	if err := WriteEngineRecord(dir, EngineRecord{Port: port, KeyFile: keyPath, Model: "model"}); err != nil {
		t.Fatal(err)
	}
	if engine, err := ConnectNativeEngine(context.Background(), dir); err != nil || engine != nil {
		t.Fatalf("wrong-key listener: %v, %v", engine, err)
	}

	// The right key but a different model id is not this run's engine.
	port = fakeNativeEngine(t, key, "other")
	if err := WriteEngineRecord(dir, EngineRecord{Port: port, KeyFile: keyPath, Model: "model"}); err != nil {
		t.Fatal(err)
	}
	if engine, err := ConnectNativeEngine(context.Background(), dir); err != nil || engine != nil {
		t.Fatalf("other model: %v, %v", engine, err)
	}

	// The key file was removed when the engine stopped.
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if engine, err := ConnectNativeEngine(context.Background(), dir); err != nil || engine != nil {
		t.Fatalf("missing key: %v, %v", engine, err)
	}
}
