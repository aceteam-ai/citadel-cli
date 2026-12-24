package localmodels

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// NativeEngineName is the engine label local tools report for the model
// started by `citadel local models run`.
const NativeEngineName = "llamacpp-local"

// engineRecordName is the record a running engine publishes in the per-user
// local model state directory, so local tools can find and authenticate to it.
const engineRecordName = "engine.json"

const (
	maxEngineRecordBytes = 4 << 10
	maxEngineKeyBytes    = 256
	engineKeyPrefix      = "engine-key-"
)

var engineAlias = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// EngineRecord says where the running engine listens, which key file it
// accepts and which model id it serves. It never holds the key itself.
type EngineRecord struct {
	Port    int    `json:"port"`
	KeyFile string `json:"key_file"`
	Model   string `json:"model"`
}

// EngineModelAlias is the model id the engine is told to report: the GGUF
// file name without its extension, or a fixed name when that is unusable.
func EngineModelAlias(model string) string {
	// The engine is Windows first; accept either separator on every OS.
	base := model[strings.LastIndexAny(model, `/\`)+1:]
	if strings.EqualFold(filepath.Ext(base), ".gguf") {
		base = base[:len(base)-len(".gguf")]
	}
	if !engineAlias.MatchString(base) {
		return "local-model"
	}
	return base
}

func (r EngineRecord) validate(stateDir string) error {
	if r.Port < 1 || r.Port > 65535 {
		return fmt.Errorf("invalid engine port")
	}
	if !engineAlias.MatchString(r.Model) {
		return fmt.Errorf("invalid engine model id")
	}
	// The key must be one of the files run creates directly in the private
	// state directory, so a record cannot point a reader at another file.
	base := filepath.Base(r.KeyFile)
	if !filepath.IsAbs(r.KeyFile) || !strings.HasPrefix(base, engineKeyPrefix) ||
		filepath.Clean(r.KeyFile) != filepath.Join(stateDir, base) {
		return fmt.Errorf("engine key file is outside the local model state directory")
	}
	return nil
}

// WriteEngineRecord publishes the record owner-only and atomically. The
// state directory must already be private (run creates the key there first).
func WriteEngineRecord(stateDir string, record EngineRecord) error {
	if !filepath.IsAbs(stateDir) {
		return fmt.Errorf("local model state directory must be absolute")
	}
	if err := record.validate(stateDir); err != nil {
		return err
	}
	if err := platform.ValidatePrivateDir(stateDir); err != nil {
		return fmt.Errorf("verify local model state directory: %w", err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, "engine-record-")
	if err != nil {
		return err
	}
	path := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(path)
		return err
	}
	if err := platform.SecurePrivateFile(path); err != nil {
		return fail(fmt.Errorf("secure engine record: %w", err))
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if err := os.Rename(path, filepath.Join(stateDir, engineRecordName)); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// ReadEngineRecord returns false with no error when no engine is recorded.
func ReadEngineRecord(stateDir string) (EngineRecord, bool, error) {
	if !filepath.IsAbs(stateDir) {
		return EngineRecord{}, false, fmt.Errorf("local model state directory must be absolute")
	}
	path := filepath.Join(stateDir, engineRecordName)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return EngineRecord{}, false, nil
	}
	if err := platform.ValidatePrivateDir(stateDir); err != nil {
		return EngineRecord{}, false, fmt.Errorf("verify local model state directory: %w", err)
	}
	data, err := readPrivateBounded(path, maxEngineRecordBytes)
	if err != nil {
		return EngineRecord{}, false, fmt.Errorf("read engine record: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var record EngineRecord
	if err := decoder.Decode(&record); err != nil {
		return EngineRecord{}, false, fmt.Errorf("decode engine record: %w", err)
	}
	if decoder.More() {
		return EngineRecord{}, false, fmt.Errorf("decode engine record: trailing data")
	}
	if err := record.validate(stateDir); err != nil {
		return EngineRecord{}, false, err
	}
	return record, true, nil
}

// RemoveEngineRecord removes the record only while it still describes this
// run, so a second engine that replaced it keeps its own record.
func RemoveEngineRecord(stateDir string, record EngineRecord) error {
	current, ok, err := ReadEngineRecord(stateDir)
	if err != nil || !ok || current != record {
		return err
	}
	err = os.Remove(filepath.Join(stateDir, engineRecordName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func readPrivateBounded(path string, limit int64) ([]byte, error) {
	f, err := platform.OpenPrivateFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file is too large")
	}
	return data, nil
}

func readEngineKey(path string) (string, error) {
	data, err := readPrivateBounded(path, maxEngineKeyBytes)
	if err != nil {
		return "", fmt.Errorf("read engine key: %w", err)
	}
	key := strings.TrimSpace(string(data))
	if raw, err := hex.DecodeString(key); err != nil || len(raw) != 32 {
		return "", fmt.Errorf("engine key file is malformed")
	}
	return key, nil
}

// NativeEngine is a recorded engine that answered with its key. The key stays
// unexported so no listing or error can render it.
type NativeEngine struct {
	Port  int
	Model string
	key   string
}

func nativeEngineClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (e NativeEngine) request(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method,
		"http://127.0.0.1:"+strconv.Itoa(e.Port)+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+e.key)
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

// ConnectNativeEngine returns the recorded engine only when it accepts the
// recorded key and reports the recorded model id. A stale record (the engine
// was killed) reads as no engine, not an error.
func ConnectNativeEngine(ctx context.Context, stateDir string) (*NativeEngine, error) {
	record, ok, err := ReadEngineRecord(stateDir)
	if err != nil || !ok {
		return nil, err
	}
	key, err := readEngineKey(record.KeyFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	engine := &NativeEngine{Port: record.Port, Model: record.Model, key: key}
	request, err := engine.request(ctx, http.MethodGet, "/v1/models", nil)
	if err != nil {
		return nil, err
	}
	response, err := nativeEngineClient(3 * time.Second).Do(request)
	if err != nil {
		return nil, nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil
	}
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&listing); err != nil {
		return nil, nil
	}
	for _, model := range listing.Data {
		if model.ID == record.Model {
			return engine, nil
		}
	}
	return nil, nil
}

// ChatCompletion posts an OpenAI chat request to the engine with its key.
// The caller owns the response body.
func (e NativeEngine) ChatCompletion(ctx context.Context, body []byte) (*http.Response, error) {
	request, err := e.request(ctx, http.MethodPost, "/v1/chat/completions", body)
	if err != nil {
		return nil, err
	}
	return nativeEngineClient(0).Do(request)
}
