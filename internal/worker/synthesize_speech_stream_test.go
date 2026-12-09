package worker

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type speechChunkWriter struct {
	NoOpStreamWriter
	mu           sync.Mutex
	chunks       [][]byte
	indexes      []int
	times        []time.Time
	failAt       int
	metadata     map[string]any
	order        []string
	failMetadata bool
}

type speechCancelWriter struct {
	*speechChunkWriter
	cancel context.CancelFunc
}

type speechBlockingHandler struct{ started chan struct{} }

func (h *speechBlockingHandler) CanHandle(jobType string) bool {
	return jobType == JobTypeSynthesizeSpeechStream
}
func (h *speechBlockingHandler) Execute(ctx context.Context, _ *Job, _ StreamWriter) (*JobResult, error) {
	close(h.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (w *speechCancelWriter) WriteChunk(content string, index int) error {
	if err := w.speechChunkWriter.WriteChunk(content, index); err != nil {
		return err
	}
	if index == 0 {
		w.cancel()
	}
	return nil
}

func (w *speechChunkWriter) WriteChunk(content string, index int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failAt >= 0 && index == w.failAt {
		return errors.New("publication failed")
	}
	b, err := base64.StdEncoding.DecodeString(content)
	if err != nil {
		return err
	}
	w.chunks = append(w.chunks, b)
	w.order = append(w.order, "chunk")
	w.indexes = append(w.indexes, index)
	w.times = append(w.times, time.Now())
	return nil
}

func (w *speechChunkWriter) WriteMetadata(data map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failMetadata {
		return errors.New("publication failed")
	}
	w.metadata = data
	w.order = append(w.order, "metadata")
	return nil
}

func speechTestHeaders(w http.ResponseWriter) {
	receipt := speechTestReceipt()
	raw, _ := json.Marshal(receipt)
	w.Header().Set("X-TTS-Receipt", base64.URLEncoding.EncodeToString(raw))
}

func speechTestReceipt() map[string]any {
	return map[string]any{
		"model_license": "MIT", "engine": "chatterbox", "voice_id": "test",
		"commercial_use": true, "watermark": "perth-implicit",
		"consent": map[string]any{
			"speaker_name": "Test Speaker", "attested_by": "test-operator",
			"statement": "I consent to this test", "attested_at": "2026-01-01T00:00:00Z",
		},
	}
}

func speechTestWAV(samples int) []byte {
	pcm := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(1000)))
	}
	wav := make([]byte, 44+len(pcm))
	copy(wav[:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], 24000)
	binary.LittleEndian.PutUint32(wav[28:], 48000)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(len(pcm)))
	copy(wav[44:], pcm)
	return wav
}

func speechTestJob(format string) *Job {
	return &Job{Type: JobTypeSynthesizeSpeechStream, SourceQueue: "jobs:node:test", Payload: map[string]any{
		"text": "Hello.", "backend": "voice-clone", "voice": "test", "sentence_index": "2", "audio_format": format,
	}}
}

func TestSynthesizeSpeechStreamFrames(t *testing.T) {
	for _, tc := range []struct {
		format    string
		frameSize int
	}{{streamPCM24K, 960}, {streamULaw8K, 160}} {
		t.Run(tc.format, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/audio/speech" || r.Method != http.MethodPost {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode: %v", err)
				}
				if body["input"] != "Hello." || body["engine"] != "chatterbox" || body["response_format"] != "wav" {
					t.Errorf("request = %#v", body)
				}
				speechTestHeaders(w)
				_, _ = w.Write(speechTestWAV(1200))
			}))
			defer srv.Close()
			h := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL})
			writer := &speechChunkWriter{failAt: -1}
			result, err := h.Execute(context.Background(), speechTestJob(tc.format), writer)
			if err != nil || result.Status != JobStatusSuccess {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if len(writer.chunks) != 3 || len(writer.chunks[0]) != tc.frameSize || writer.indexes[0] != 0 || writer.indexes[2] != 2 {
				t.Fatalf("chunks=%d indexes=%v first=%d", len(writer.chunks), writer.indexes, len(writer.chunks[0]))
			}
			if len(writer.order) != 4 || writer.order[0] != "metadata" || writer.order[1] != "chunk" {
				t.Fatalf("event order = %v", writer.order)
			}
			metadataReceipt := writer.metadata["receipt"].(map[string]any)
			if metadataReceipt["watermark"] != "perth-implicit" || metadataReceipt["voice_id"] != "test" {
				t.Fatalf("metadata receipt = %#v", metadataReceipt)
			}
			if elapsed := writer.times[2].Sub(writer.times[0]); elapsed < 35*time.Millisecond {
				t.Fatalf("audio frames were published in a burst: %v", elapsed)
			}
			if result.Output["chunk_count"] != 3 || result.Output["sentence_index"] != 2 {
				t.Errorf("output=%#v", result.Output)
			}
			receipt := result.Output["receipt"].(map[string]any)
			if receipt["ttfa_ms"] == nil || receipt["rtf"] == nil {
				t.Errorf("missing receipt: %#v", receipt)
			}
			if gap, ok := receipt["max_inter_sentence_gap_ms"].(int); !ok || gap != 0 {
				t.Errorf("single-sentence gap = %#v, want zero", receipt["max_inter_sentence_gap_ms"])
			}
		})
	}
}

func TestSynthesizeSpeechStreamCancelInFlight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &speechChunkWriter{failAt: -1}
	done := make(chan error, 1)
	go func() {
		_, err := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL}).Execute(ctx, speechTestJob(streamPCM24K), writer)
		done <- err
	}()
	<-started
	stop := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel err=%v", err)
		}
		if time.Since(stop) > 200*time.Millisecond {
			t.Fatalf("cancel took %v", time.Since(stop))
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight sidecar request did not stop")
	}
	if len(writer.chunks) != 0 {
		t.Fatal("audio published after cancellation")
	}
}

func TestSynthesizeSpeechStreamBargeInDropsUnsentFrames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		speechTestHeaders(w)
		_, _ = w.Write(speechTestWAV(24000))
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &speechCancelWriter{speechChunkWriter: &speechChunkWriter{failAt: -1}, cancel: cancel}
	started := time.Now()
	result, err := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL}).Execute(ctx, speechTestJob(streamPCM24K), writer)
	if !errors.Is(err, context.Canceled) || result.Status != JobStatusTerminalFailure || len(writer.chunks) != 1 {
		t.Fatalf("barge-in result=%+v err=%v chunks=%d", result, err, len(writer.chunks))
	}
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("barge-in stopped after %v", elapsed)
	}
}

func TestSynthesizeSpeechStreamFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { speechTestHeaders(w); _, _ = w.Write(speechTestWAV(480)) }))
	defer srv.Close()
	h := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL})
	job := speechTestJob(streamPCM24K)
	job.Payload["text"] = "secret sentence"
	result, err := h.Execute(context.Background(), job, &speechChunkWriter{failAt: 0})
	if err == nil || result.Status != JobStatusTerminalFailure || strings.Contains(err.Error(), "secret sentence") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	job.Payload["audio_format"] = "mp3"
	if _, err := h.Execute(context.Background(), job, &speechChunkWriter{failAt: -1}); err == nil {
		t.Fatal("unsupported format accepted")
	}
	job.Payload["audio_format"] = streamPCM24K
	job.SourceQueue = "jobs:shared"
	if _, err := h.Execute(context.Background(), job, &speechChunkWriter{failAt: -1}); err == nil {
		t.Fatal("shared stream accepted")
	}
}

func TestSynthesizeSpeechStreamRejectsMalformedWAV(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		speechTestHeaders(w)
		_, _ = w.Write([]byte("not a wav"))
	}))
	defer srv.Close()
	writer := &speechChunkWriter{failAt: -1}
	result, err := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL}).Execute(context.Background(), speechTestJob(streamPCM24K), writer)
	if err == nil || result.Status != JobStatusTerminalFailure || len(writer.chunks) != 0 {
		t.Fatalf("malformed audio result=%+v err=%v chunks=%d", result, err, len(writer.chunks))
	}
}

func TestSynthesizeSpeechStreamRejectsUnverifiedProvenanceBeforeAudio(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(http.ResponseWriter, map[string]any)
	}{
		{"missing receipt", func(_ http.ResponseWriter, r map[string]any) { clear(r) }},
		{"wrong engine", func(_ http.ResponseWriter, r map[string]any) { r["engine"] = "other" }},
		{"wrong voice", func(_ http.ResponseWriter, r map[string]any) { r["voice_id"] = "other" }},
		{"missing watermark", func(_ http.ResponseWriter, r map[string]any) { delete(r, "watermark") }},
		{"false watermark", func(_ http.ResponseWriter, r map[string]any) { r["watermark"] = false }},
		{"missing commercial flag", func(_ http.ResponseWriter, r map[string]any) { delete(r, "commercial_use") }},
		{"missing consent", func(_ http.ResponseWriter, r map[string]any) { delete(r, "consent") }},
		{"incomplete consent", func(_ http.ResponseWriter, r map[string]any) {
			delete(r["consent"].(map[string]any), "statement")
		}},
		{"header mismatch", func(w http.ResponseWriter, _ map[string]any) { w.Header().Set("X-TTS-Engine", "other") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				receipt := speechTestReceipt()
				tc.modify(w, receipt)
				if len(receipt) != 0 {
					raw, _ := json.Marshal(receipt)
					w.Header().Set("X-TTS-Receipt", base64.URLEncoding.EncodeToString(raw))
				}
				_, _ = w.Write(speechTestWAV(480))
			}))
			defer srv.Close()
			writer := &speechChunkWriter{failAt: -1}
			result, err := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL}).Execute(context.Background(), speechTestJob(streamPCM24K), writer)
			if err == nil || result.Status != JobStatusTerminalFailure || len(writer.chunks) != 0 || writer.metadata != nil {
				t.Fatalf("result=%+v err=%v chunks=%d metadata=%v", result, err, len(writer.chunks), writer.metadata)
			}
		})
	}
}

func TestSynthesizeSpeechStreamMetadataPublishFailureDropsAudio(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		speechTestHeaders(w)
		_, _ = w.Write(speechTestWAV(480))
	}))
	defer srv.Close()
	writer := &speechChunkWriter{failAt: -1, failMetadata: true}
	result, err := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL}).Execute(context.Background(), speechTestJob(streamPCM24K), writer)
	if err == nil || result.Status != JobStatusTerminalFailure || len(writer.chunks) != 0 {
		t.Fatalf("result=%+v err=%v chunks=%d", result, err, len(writer.chunks))
	}
}

func TestSynthesizeSpeechStreamRunnerWrappersKeepMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		speechTestHeaders(w)
		_, _ = w.Write(speechTestWAV(480))
	}))
	defer srv.Close()
	// The durable fixture intercepts the process default transport for API
	// calls. Keep the sidecar loopback transport independent of that fixture.
	h := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{
		BaseURL: srv.URL, HTTPClient: &http.Client{Transport: http.DefaultTransport},
	})
	for _, durable := range []bool{false, true} {
		name := "ordinary"
		if durable {
			name = "durable"
		}
		t.Run(name, func(t *testing.T) {
			job := speechTestJob(streamPCM24K)
			if durable {
				fixture := newDeliveryFixture(t, JobTypeSynthesizeSpeechStream, `{}`)
				job = fixture.job
				job.Payload = speechTestJob(streamPCM24K).Payload
				job.SourceQueue = "jobs:node:test"
			}
			job.clock = newDeliveryClock(time.Now, nil)
			writer := &speechChunkWriter{failAt: -1}
			runner := &Runner{streamWriterFactory: func(*Job) StreamWriter { return writer }}
			stream := handlerDeliveryStream(job, runner.newStreamWriter(job))
			result, err := h.Execute(context.Background(), job, stream)
			if err != nil || result.Status != JobStatusSuccess || len(writer.order) != 2 ||
				writer.order[0] != "metadata" || writer.order[1] != "chunk" {
				t.Fatalf("result=%+v err=%v order=%v", result, err, writer.order)
			}
		})
	}
}

func TestSynthesizeSpeechStreamRunnerUnsupportedMetadataFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		speechTestHeaders(w)
		_, _ = w.Write(speechTestWAV(480))
	}))
	defer srv.Close()
	job := speechTestJob(streamPCM24K)
	job.clock = newDeliveryClock(time.Now, nil)
	runner := &Runner{streamWriterFactory: func(*Job) StreamWriter { return &NoOpStreamWriter{} }}
	result, err := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL}).Execute(context.Background(), job, runner.newStreamWriter(job))
	if err == nil || result.Status != JobStatusTerminalFailure || !strings.Contains(err.Error(), "metadata publication failed") {
		t.Fatalf("unsupported metadata result=%+v err=%v", result, err)
	}
}

func TestSynthesizeSpeechStreamRejectsInvalidRIFFLength(t *testing.T) {
	for _, tc := range []struct {
		name string
		size func([]byte) uint32
	}{
		{name: "undersized", size: func([]byte) uint32 { return 4 }},
		{name: "incomplete chunk header", size: func([]byte) uint32 { return 32 }},
		{name: "oversized", size: func(wav []byte) uint32 { return uint32(len(wav) - 7) }},
		{name: "partial data chunk", size: func(wav []byte) uint32 { return uint32(len(wav) - 9) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wav := speechTestWAV(480)
			binary.LittleEndian.PutUint32(wav[4:8], tc.size(wav))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				speechTestHeaders(w)
				_, _ = w.Write(wav)
			}))
			defer srv.Close()
			writer := &speechChunkWriter{failAt: -1}
			result, err := NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{BaseURL: srv.URL}).Execute(context.Background(), speechTestJob(streamPCM24K), writer)
			if err == nil || result.Status != JobStatusTerminalFailure || len(writer.chunks) != 0 {
				t.Fatalf("invalid RIFF result=%+v err=%v chunks=%d", result, err, len(writer.chunks))
			}
		})
	}
}

func TestSpeechStreamPCMRejectsMissingChunkPadding(t *testing.T) {
	wav := speechTestWAV(480)
	wav = append(wav, []byte{'J', 'U', 'N', 'K', 1, 0, 0, 0, 42}...)
	binary.LittleEndian.PutUint32(wav[4:8], uint32(len(wav)-8))
	if _, err := speechStreamPCM(wav); err == nil {
		t.Fatal("accepted odd-length chunk without its pad byte")
	}
}

func TestSynthesizeSpeechStreamCancellationWatcher(t *testing.T) {
	source := &MockJobSource{}
	runner := &Runner{source: source}
	job := speechTestJob(streamPCM24K)
	job.ID = "speech-cancel-test"
	ctx, stop := runner.watchHuddleCancellation(context.Background(), job)
	source.SetCancelled(job.ID)
	select {
	case <-ctx.Done():
		if !stop() {
			t.Fatal("cancellation marker was not observed")
		}
	case <-time.After(500 * time.Millisecond):
		stop()
		t.Fatal("speech cancellation marker was not observed promptly")
	}
}

func TestSynthesizeSpeechStreamRunnerPublishesCancelledTerminal(t *testing.T) {
	job := speechTestJob(streamPCM24K)
	job.ID = "speech-runner-cancel"
	source := NewMockJobSource("test", nil)
	handler := &speechBlockingHandler{started: make(chan struct{})}
	runner := NewRunner(source, []JobHandler{handler}, RunnerConfig{ActivityFn: func(string, string) {}})
	stream := &recordingStreamWriter{}
	done := make(chan bool, 1)
	go func() { done <- runner.executeJob(context.Background(), job, stream, time.Now(), false, 0) }()
	<-handler.started
	source.SetCancelled(job.ID)
	select {
	case ok := <-done:
		if ok {
			t.Fatal("cancelled speech reported success")
		}
	case <-time.After(time.Second):
		t.Fatal("speech runner did not stop after cancellation")
	}
	if !stream.cancelled || stream.errored || stream.ended {
		t.Fatalf("terminal events: cancelled=%v error=%v end=%v", stream.cancelled, stream.errored, stream.ended)
	}
	if len(source.AckedJobs()) != 1 || len(source.NackedJobs()) != 0 || len(source.FailedJobs()) != 0 {
		t.Fatalf("ack/nack/fail=%d/%d/%d", len(source.AckedJobs()), len(source.NackedJobs()), len(source.FailedJobs()))
	}
}
