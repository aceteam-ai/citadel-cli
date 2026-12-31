package deskstream

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

func TestStreamRefusesDisabledDesktopBeforeUpgrade(t *testing.T) {
	s := NewServer(Config{PermissionSource: func() (*config.Permissions, error) {
		return &config.Permissions{Desktop: false}, nil
	}})
	r := httptest.NewRequest(http.MethodGet, StreamPath, nil)
	w := httptest.NewRecorder()
	s.handleStream(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
}
