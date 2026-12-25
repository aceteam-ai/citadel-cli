package jobs

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

// audio8Stub serves a voice-clone module that has the audio8 engine. It
// records the synthesis body and the paths it was asked for.
func audio8Stub(t *testing.T, gotBody *map[string]any, paths *[]string, infoBody string, disabled bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*paths = append(*paths, r.URL.Path)
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"up","model_loaded":true}`))
		case "/info":
			if infoBody == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(infoBody))
		case "/v1/audio/speech":
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, gotBody)
			if disabled {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"detail":"engine audio8 is disabled on this node"}`))
				return
			}
			receipt := `{"model_license":"Apache-2.0","engine":"audio8","voice_id":"voice_abc","commercial_use":true}`
			w.Header().Set("X-TTS-Model-License", "Apache-2.0")
			w.Header().Set("X-TTS-Engine", "audio8")
			w.Header().Set("X-TTS-Receipt", base64.URLEncoding.EncodeToString([]byte(receipt)))
			_, _ = w.Write([]byte("ID3-fake-mp3"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestSynthesizeSpeech_Audio8EngineForwardedWithReceipt(t *testing.T) {
	var body map[string]any
	var paths []string
	srv := audio8Stub(t, &body, &paths, "", false)
	defer srv.Close()

	h := &SynthesizeSpeechHandler{BaseURLs: map[string]string{"voice-clone": srv.URL}}
	out, err := h.Execute(JobContext{}, &nexus.Job{
		ID:      "a8",
		Type:    "SYNTHESIZE_SPEECH",
		Payload: map[string]string{"text": "hi", "backend": "voice-clone", "engine": "audio8", "voice": "voice_abc"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body["engine"] != "audio8" {
		t.Fatalf("forwarded engine = %v, want audio8", body["engine"])
	}
	var res map[string]any
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("result not JSON: %v", err)
	}
	receipt, _ := res["receipt"].(map[string]any)
	if receipt["model_license"] != "Apache-2.0" || receipt["engine"] != "audio8" || receipt["commercial_use"] != true {
		t.Fatalf("receipt lost license fields: %v", receipt)
	}
}

func TestSynthesizeSpeech_Audio8DisabledReturnsModuleRefusal(t *testing.T) {
	var body map[string]any
	var paths []string
	srv := audio8Stub(t, &body, &paths, "", true)
	defer srv.Close()

	h := &SynthesizeSpeechHandler{BaseURLs: map[string]string{"voice-clone": srv.URL}}
	_, err := h.Execute(JobContext{}, &nexus.Job{
		ID:      "a8-off",
		Type:    "SYNTHESIZE_SPEECH",
		Payload: map[string]string{"text": "hi", "backend": "voice-clone", "engine": "audio8"},
	})
	if err == nil || !strings.Contains(err.Error(), "engine audio8 is disabled") {
		t.Fatalf("want the module's refusal, got %v", err)
	}
	speechCalls := 0
	for _, p := range paths {
		if p == "/v1/audio/speech" {
			speechCalls++
		}
	}
	if speechCalls != 1 {
		t.Fatalf("speech requested %d times, want exactly 1 (no fallback)", speechCalls)
	}
}

func TestSynthesizeSpeech_InfoPassthroughIsVerbatim(t *testing.T) {
	info := `{"engines":{"chatterbox":{"enabled":true,"loaded":true,"license":"MIT"},` +
		`"audio8":{"enabled":false,"loaded":false,"license":"Apache-2.0"}},"default_engine":"chatterbox"}`
	var body map[string]any
	var paths []string
	srv := audio8Stub(t, &body, &paths, info, false)
	defer srv.Close()

	h := &SynthesizeSpeechHandler{BaseURLs: map[string]string{"voice-clone": srv.URL}}
	out, err := h.Execute(JobContext{}, &nexus.Job{
		ID:      "info",
		Type:    "SYNTHESIZE_SPEECH",
		Payload: map[string]string{"backend": "voice-clone", "action": "info"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(out) != info {
		t.Fatalf("info body changed:\n got %s\nwant %s", out, info)
	}
	if len(paths) != 1 || paths[0] != "/info" {
		t.Fatalf("info action made requests %v, want only /info", paths)
	}
}

func TestSynthesizeSpeech_InfoPassthroughRefusals(t *testing.T) {
	cases := map[string]string{
		"not found":  "",
		"not object": `["chatterbox"]`,
		"oversized":  `{"x":"` + strings.Repeat("a", synthesizeInfoMaxBytes) + `"}`,
	}
	for name, info := range cases {
		t.Run(name, func(t *testing.T) {
			var body map[string]any
			var paths []string
			srv := audio8Stub(t, &body, &paths, info, false)
			defer srv.Close()
			h := &SynthesizeSpeechHandler{BaseURLs: map[string]string{"voice-clone": srv.URL}}
			out, err := h.Execute(JobContext{}, &nexus.Job{
				ID:      "info-bad",
				Type:    "SYNTHESIZE_SPEECH",
				Payload: map[string]string{"backend": "voice-clone", "action": "info"},
			})
			if err == nil || out != nil {
				t.Fatalf("want refusal with no output, got out=%q err=%v", out, err)
			}
		})
	}

	h := &SynthesizeSpeechHandler{BaseURLs: map[string]string{"voice-clone": "http://127.0.0.1:1"}}
	if _, err := h.Execute(JobContext{}, &nexus.Job{
		ID:      "bad-action",
		Type:    "SYNTHESIZE_SPEECH",
		Payload: map[string]string{"text": "hi", "backend": "voice-clone", "action": "voices"},
	}); err == nil || !strings.Contains(err.Error(), "unsupported SYNTHESIZE_SPEECH action") {
		t.Fatalf("unknown action must fail before any request, got %v", err)
	}
}
