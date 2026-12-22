package cobrowsestream

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// FileStagingSession is the one session-scoped operation exposed by the direct
// binary transport. The manager still owns name checks, private create-only
// writes, metadata audit, and teardown.
type FileStagingSession interface {
	Session
	CanStageFile(id string) bool
	StageFile(id, name string, data []byte) (platform.StagedFile, error)
}

// Two uploads can each hold the maximum file size while their bodies are read.
const maxConcurrentStageFiles = 2

// RegisterStageFileControlRoute serves uploads only behind the control
// listener's verified coordinator identity gate. The stream listener never
// mounts this mutating route.
func (s *Server) RegisterStageFileControlRoute(mux *http.ServeMux, requireCoordinator func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc(StageFilePath, requireCoordinator(s.guardLocalhost(s.handleStageFile)))
}

func (s *Server) handleStageFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cfg.FilesAllowed == nil || !s.cfg.FilesAllowed() {
		http.Error(w, "files permission required", http.StatusForbidden)
		return
	}
	stage, ok := s.session.(FileStagingSession)
	if !ok {
		http.Error(w, "session file staging unavailable", http.StatusNotImplemented)
		return
	}
	id, name := r.URL.Query().Get("id"), r.URL.Query().Get("name")
	if id == "" || platform.ValidateStagedName(name) != nil {
		http.Error(w, "invalid session or file name", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(r.Header.Get("Content-Type")) != "application/octet-stream" {
		http.Error(w, "binary content type required", http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > platform.MaxCobrowseStagedFileBytes {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		return
	}
	select {
	case s.stageSlots <- struct{}{}:
		defer func() { <-s.stageSlots }()
	default:
		http.Error(w, "file staging busy", http.StatusTooManyRequests)
		return
	}
	if !stage.CanStageFile(id) {
		http.Error(w, "session file staging refused", http.StatusConflict)
		return
	}
	// This server has no global read timeout because WebSocket sessions are
	// long-lived. Bound the upload body separately so stalled readers release
	// the shared staging slots.
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.stageReadTimeout)); err != nil {
		http.Error(w, "file staging unavailable", http.StatusServiceUnavailable)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, platform.MaxCobrowseStagedFileBytes+1))
	if err != nil {
		http.Error(w, "could not read file", http.StatusBadRequest)
		return
	}
	if len(data) > platform.MaxCobrowseStagedFileBytes {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		return
	}
	if len(data) == 0 {
		http.Error(w, "file is empty", http.StatusBadRequest)
		return
	}
	if !s.cfg.FilesAllowed() {
		http.Error(w, "files permission required", http.StatusForbidden)
		return
	}
	file, err := stage.StageFile(id, name, data)
	if err != nil {
		if errors.Is(err, platform.ErrStagedTooLarge) {
			http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
			return
		}
		// Do not expose private staging paths or browser details to a mesh peer.
		http.Error(w, "session file staging refused", http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = json.NewEncoder(w).Encode(file)
}
