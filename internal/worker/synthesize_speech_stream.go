package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	embeddedservices "github.com/aceteam-ai/citadel-cli/services"
)

const (
	streamPCM24K        = "pcm_s16le_24k_mono"
	streamULaw8K        = "g711_ulaw_8k_mono"
	streamFrameDuration = 20 * time.Millisecond
	streamMaxWAVBytes   = 8 << 20
)

// SynthesizeSpeechStreamConfig permits a loopback test server and clock to be
// supplied without ever changing the production sidecar address.
type SynthesizeSpeechStreamConfig struct {
	BaseURL    string
	HTTPClient *http.Client
	Now        func() time.Time
}

type synthesizeSpeechStreamHandler struct {
	baseURL string
	client  *http.Client
	now     func() time.Time
}

func NewSynthesizeSpeechStreamHandler(cfg SynthesizeSpeechStreamConfig) JobHandler {
	if cfg.BaseURL == "" {
		cfg.BaseURL = fmt.Sprintf("http://localhost:%d", embeddedservices.VoiceCloneHostPort)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &synthesizeSpeechStreamHandler{baseURL: cfg.BaseURL, client: cfg.HTTPClient, now: cfg.Now}
}

func (h *synthesizeSpeechStreamHandler) CanHandle(jobType string) bool {
	return jobType == JobTypeSynthesizeSpeechStream
}

func speechStreamFailure(err error) (*JobResult, error) {
	return &JobResult{Status: JobStatusTerminalFailure, Error: err}, err
}

func (h *synthesizeSpeechStreamHandler) Execute(ctx context.Context, job *Job, stream StreamWriter) (*JobResult, error) {
	if stream == nil || job == nil || job.Payload == nil {
		return speechStreamFailure(errors.New("speech stream requires a job stream and payload"))
	}
	if !isPerNodeStream(job.SourceQueue) {
		return speechStreamFailure(errors.New("speech stream requires a per-node job stream"))
	}
	text, ok := job.Payload["text"].(string)
	if !ok || strings.TrimSpace(text) == "" || len(text) > 2000 {
		return speechStreamFailure(errors.New("speech stream text must contain 1 to 2000 bytes"))
	}
	if job.Payload["backend"] != "voice-clone" {
		return speechStreamFailure(errors.New("speech stream requires the voice-clone backend"))
	}
	voice, ok := job.Payload["voice"].(string)
	if !ok || voice == "" || len(voice) > 128 {
		return speechStreamFailure(errors.New("speech stream requires a bounded voice identifier"))
	}
	format, ok := job.Payload["audio_format"].(string)
	if !ok || (format != streamPCM24K && format != streamULaw8K) {
		return speechStreamFailure(errors.New("speech stream audio_format is unsupported"))
	}
	indexString, ok := job.Payload["sentence_index"].(string)
	if !ok {
		return speechStreamFailure(errors.New("speech stream sentence_index is required"))
	}
	sentenceIndex, err := strconv.Atoi(indexString)
	if err != nil || sentenceIndex < 0 || sentenceIndex > 10000 {
		return speechStreamFailure(errors.New("speech stream sentence_index is invalid"))
	}
	if err := ctx.Err(); err != nil {
		return speechStreamFailure(err)
	}

	// The sidecar keeps its model loaded between requests. Asking it for WAV
	// avoids a compressed-container buffer and lets this node frame raw audio.
	requestBody, err := json.Marshal(map[string]any{
		"input": text, "voice": voice, "engine": "chatterbox", "response_format": "wav",
	})
	if err != nil {
		return speechStreamFailure(errors.New("speech stream request could not be encoded"))
	}
	started := h.now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+"/v1/audio/speech", bytes.NewReader(requestBody))
	if err != nil {
		return speechStreamFailure(errors.New("speech stream request could not be built"))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return speechStreamFailure(ctx.Err())
		}
		return speechStreamFailure(errors.New("speech stream sidecar request failed"))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return speechStreamFailure(fmt.Errorf("speech stream sidecar returned status %d", resp.StatusCode))
	}
	provenance, err := speechStreamProvenance(resp.Header, voice)
	if err != nil {
		return speechStreamFailure(err)
	}
	wav, err := io.ReadAll(io.LimitReader(resp.Body, streamMaxWAVBytes+1))
	if err != nil || len(wav) > streamMaxWAVBytes {
		if ctx.Err() != nil {
			return speechStreamFailure(ctx.Err())
		}
		return speechStreamFailure(errors.New("speech stream sidecar response is invalid or oversized"))
	}
	pcm, err := speechStreamPCM(wav)
	if err != nil {
		return speechStreamFailure(err)
	}
	synthesisTime := h.now().Sub(started)
	audioDuration := float64(len(pcm)) / (24000 * 2)
	if format == streamULaw8K {
		pcm = speechStreamULaw(pcm)
	}
	frameBytes := 960
	if format == streamULaw8K {
		frameBytes = 160
	}
	metadataWriter, ok := stream.(StreamMetadataWriter)
	if !ok {
		return speechStreamFailure(errors.New("speech stream metadata channel unavailable"))
	}
	if err := ctx.Err(); err != nil {
		return speechStreamFailure(err)
	}
	if err := metadataWriter.WriteMetadata(map[string]any{
		"stream_version": 1,
		"sentence_index": sentenceIndex,
		"audio_format":   format,
		"receipt":        provenance,
	}); err != nil {
		return speechStreamFailure(errors.New("speech stream metadata publication failed"))
	}
	firstAudio := time.Time{}
	chunkCount := 0
	for offset := 0; offset < len(pcm); offset += frameBytes {
		if chunkCount > 0 {
			frameDelay := time.NewTimer(streamFrameDuration)
			select {
			case <-ctx.Done():
				frameDelay.Stop()
				return speechStreamFailure(ctx.Err())
			case <-frameDelay.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return speechStreamFailure(err)
		}
		end := offset + frameBytes
		if end > len(pcm) {
			end = len(pcm)
		}
		if err := stream.WriteChunk(base64.StdEncoding.EncodeToString(pcm[offset:end]), chunkCount); err != nil {
			return speechStreamFailure(errors.New("speech stream chunk publication failed"))
		}
		if firstAudio.IsZero() {
			firstAudio = h.now()
		}
		chunkCount++
	}
	if err := ctx.Err(); err != nil {
		return speechStreamFailure(err)
	}
	if chunkCount == 0 {
		return speechStreamFailure(errors.New("speech stream produced no audio"))
	}
	return &JobResult{Status: JobStatusSuccess, Output: map[string]any{
		"stream_version": 1,
		"sentence_index": sentenceIndex,
		"chunk_count":    chunkCount,
		"audio_format":   format,
		"receipt": map[string]any{
			"ttfa_ms":                   firstAudio.Sub(started).Milliseconds(),
			"rtf":                       synthesisTime.Seconds() / audioDuration,
			"max_inter_sentence_gap_ms": 0,
			"model_license":             provenance["model_license"],
			"engine":                    provenance["engine"],
			"voice_id":                  provenance["voice_id"],
			"commercial_use":            provenance["commercial_use"],
			"watermark":                 provenance["watermark"],
			"consent":                   provenance["consent"],
		},
	}}, nil
}

// The sidecar receipt is the only evidence that the selected engine emitted
// watermarked audio. Do not let a header-only claim or a malformed receipt
// authorize chunk delivery to the bridge.
func speechStreamProvenance(headers http.Header, expectedVoice string) (map[string]any, error) {
	const invalid = "speech stream sidecar provenance is missing or invalid"
	encoded := headers.Get("X-TTS-Receipt")
	if encoded == "" || len(encoded) > 16384 {
		return nil, errors.New(invalid)
	}
	decoded, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New(invalid)
	}
	var raw map[string]any
	if err := json.Unmarshal(decoded, &raw); err != nil {
		return nil, errors.New(invalid)
	}
	license, licenseOK := raw["model_license"].(string)
	engine, engineOK := raw["engine"].(string)
	voice, voiceOK := raw["voice_id"].(string)
	commercial, commercialOK := raw["commercial_use"].(bool)
	watermark, watermarkOK := raw["watermark"].(string)
	consent, consentOK := raw["consent"].(map[string]any)
	if !licenseOK || strings.TrimSpace(license) == "" || !engineOK || engine != "chatterbox" ||
		!voiceOK || voice != expectedVoice || !commercialOK || !watermarkOK ||
		(watermark != "perth-implicit" && watermark != "perth") || !consentOK || len(consent) == 0 {
		return nil, errors.New(invalid)
	}
	for _, field := range []string{"speaker_name", "attested_by", "statement", "attested_at"} {
		value, ok := consent[field].(string)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, errors.New(invalid)
		}
	}
	for name, expected := range map[string]string{
		"X-TTS-Model-License": license, "X-TTS-Engine": engine, "X-TTS-Voice-Id": voice,
	} {
		if value := headers.Get(name); value != "" && value != expected {
			return nil, errors.New(invalid)
		}
	}
	return map[string]any{
		"model_license": license, "engine": engine, "voice_id": voice,
		"commercial_use": commercial, "watermark": watermark, "consent": consent,
	}, nil
}

// speechStreamPCM accepts only the exact mono PCM16/24 kHz container the
// voice-clone service is expected to return. Ancillary RIFF chunks are skipped.
func speechStreamPCM(wav []byte) ([]byte, error) {
	if len(wav) < 12 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, errors.New("speech stream sidecar returned invalid WAV")
	}
	riffEnd := uint64(binary.LittleEndian.Uint32(wav[4:8])) + 8
	if riffEnd > uint64(len(wav)) {
		return nil, errors.New("speech stream sidecar returned truncated WAV")
	}
	if riffEnd < 12 {
		return nil, errors.New("speech stream sidecar returned invalid WAV")
	}
	validFormat := false
	var audio []byte
	for pos := 12; pos < int(riffEnd); {
		if int(riffEnd)-pos < 8 {
			return nil, errors.New("speech stream sidecar returned incomplete WAV chunk header")
		}
		size := uint64(binary.LittleEndian.Uint32(wav[pos+4 : pos+8]))
		start := pos + 8
		chunkEnd := uint64(start) + size
		paddedEnd := chunkEnd + (size & 1)
		if paddedEnd > riffEnd {
			return nil, errors.New("speech stream sidecar returned truncated WAV chunk")
		}
		chunk := wav[start:int(chunkEnd)]
		switch string(wav[pos : pos+4]) {
		case "fmt ":
			validFormat = len(chunk) >= 16 && binary.LittleEndian.Uint16(chunk[:2]) == 1 &&
				binary.LittleEndian.Uint16(chunk[2:4]) == 1 && binary.LittleEndian.Uint32(chunk[4:8]) == 24000 &&
				binary.LittleEndian.Uint16(chunk[12:14]) == 2 && binary.LittleEndian.Uint16(chunk[14:16]) == 16
		case "data":
			audio = chunk
		}
		pos = int(paddedEnd)
	}
	if !validFormat || len(audio) == 0 || len(audio)%2 != 0 {
		return nil, errors.New("speech stream sidecar returned unsupported WAV audio")
	}
	return audio, nil
}

func speechStreamULaw(pcm []byte) []byte {
	frameCount := len(pcm) / 6
	out := make([]byte, frameCount)
	for i := 0; i < frameCount; i++ {
		p := i * 6
		sum := int(int16(binary.LittleEndian.Uint16(pcm[p:p+2]))) +
			int(int16(binary.LittleEndian.Uint16(pcm[p+2:p+4]))) +
			int(int16(binary.LittleEndian.Uint16(pcm[p+4:p+6])))
		out[i] = speechStreamMuLawSample(int16(sum / 3))
	}
	return out
}

func speechStreamMuLawSample(sample int16) byte {
	s := int(sample)
	sign := byte(0)
	if s < 0 {
		s = -s
		sign = 0x80
	}
	if s > 32635 {
		s = 32635
	}
	s += 0x84
	exponent := 7
	for mask := 0x4000; exponent > 0 && s&mask == 0; mask >>= 1 {
		exponent--
	}
	mantissa := (s >> (exponent + 3)) & 0x0f
	return ^(sign | byte(exponent<<4) | byte(mantissa))
}
