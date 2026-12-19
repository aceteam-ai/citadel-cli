package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxSessionDownloads = 128
const MaxCobrowseDownloadReadBytes = 8 << 20

var (
	ErrDownloadUnavailable = errors.New("session download unavailable")
	ErrDownloadIncomplete  = errors.New("session download is not complete")
	ErrDownloadTooLarge    = errors.New("session download exceeds read limit")
)

var browserDownloadUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// SessionDownload is a bounded, session-local view of one browser download.
// Its id is a digest of the on-disk name, never a filesystem path.
type SessionDownload struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Size          int64  `json:"size"`
	ModifiedAt    string `json:"modified_at"`
	State         string `json:"state"`
	ReceivedBytes int64  `json:"received_bytes,omitempty"`
	TotalBytes    int64  `json:"total_bytes,omitempty"`
}

type downloadProgress struct {
	name, state     string
	received, total int64
}

type sessionDownloadEvents struct {
	mu     sync.Mutex
	byGUID map[string]downloadProgress
}

func (e *sessionDownloadEvents) update(guid, name, state string, received, total int64) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.byGUID == nil {
		e.byGUID = make(map[string]downloadProgress)
	}
	if _, known := e.byGUID[guid]; !known && len(e.byGUID) >= maxSessionDownloads {
		for old, entry := range e.byGUID {
			if entry.state == "completed" || entry.state == "canceled" {
				delete(e.byGUID, old)
				break
			}
		}
		if len(e.byGUID) >= maxSessionDownloads {
			return
		}
	}
	p := e.byGUID[guid]
	if name != "" {
		p.name = name
	}
	if state != "" {
		p.state = state
	}
	if received >= 0 {
		p.received = received
	}
	if total >= 0 {
		p.total = total
	}
	e.byGUID[guid] = p
}

func (e *sessionDownloadEvents) snapshot() map[string]downloadProgress {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]downloadProgress, len(e.byGUID))
	for k, v := range e.byGUID {
		out[k] = v
	}
	return out
}

func downloadFileID(sessionID, name string) string {
	identity := name
	if len(name) > 36 && browserDownloadUUID.MatchString(name[:36]) && (name[36] == '-' || name[36:] == ".crdownload") {
		identity = name[:36]
	}
	sum := sha256.Sum256([]byte(sessionID + "\x00" + identity))
	return hex.EncodeToString(sum[:])
}

func downloadProgressForFile(name string, events map[string]downloadProgress) downloadProgress {
	for guid, p := range events {
		if name == guid || strings.HasPrefix(name, guid+"-") || name == guid+".crdownload" {
			return p
		}
	}
	return downloadProgress{}
}

func sessionDownloadsDir(s *cobrowseSession) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc == nil || (s.state != SessionRunning && s.state != SessionAttached) {
		return "", ErrNotStarted
	}
	select {
	case <-s.proc.exited:
		return "", ErrNotStarted
	default:
	}
	root := s.workDir
	if root == "" {
		root = s.profile
	}
	return filepath.Join(root, "downloads"), nil
}

// ListSessionDownloads refuses an unknown session, an unsafe folder, or a
// directory with more than the configured number of entries.
func (m *CobrowseSessionManager) ListSessionDownloads(id string) ([]SessionDownload, error) {
	m.Recover()
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return nil, ErrNotStarted
	}
	s.mu.Lock()
	handedOff := s.humanDrivingLocked()
	s.mu.Unlock()
	if handedOff {
		return nil, ErrHandedOff
	}
	dir, err := sessionDownloadsDir(s)
	if err != nil {
		return nil, err
	}
	if !privateSessionDownloadsDir(dir) {
		return nil, errors.New("session download directory is unavailable")
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(maxSessionDownloads + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > maxSessionDownloads {
		return nil, fmt.Errorf("session download count exceeds %d", maxSessionDownloads)
	}
	s.mu.Lock()
	var events map[string]downloadProgress
	if s.proc != nil {
		events = s.proc.downloads.snapshot()
	}
	s.mu.Unlock()
	out := make([]SessionDownload, 0, len(names))
	for _, name := range names {
		if name == "." || name == ".." || filepath.Base(name) != name {
			return nil, errors.New("unsafe session download name")
		}
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("unsafe session download entry")
		}
		p := downloadProgressForFile(name, events)
		state := p.state
		if state == "" {
			state = "completed"
		}
		if strings.HasSuffix(name, ".crdownload") && state != "canceled" {
			state = "in_progress"
		}
		if state == "inProgress" {
			state = "in_progress"
		}
		safe := safeDownloadName(name)
		if len(name) > 37 && browserDownloadUUID.MatchString(name[:36]) && name[36] == '-' {
			safe = safeDownloadName(name[37:])
		}
		if p.name != "" {
			safe = p.name
		}
		out = append(out, SessionDownload{ID: downloadFileID(id, name), Name: safe, Size: info.Size(), ModifiedAt: info.ModTime().UTC().Format(time.RFC3339), State: state, ReceivedBytes: p.received, TotalBytes: p.total})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	m.mu.Lock()
	still := m.sessions[id] == s
	m.mu.Unlock()
	if !still {
		return nil, ErrNotStarted
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.humanDrivingLocked() {
		return nil, ErrHandedOff
	}
	return out, nil
}

// openSessionDownload resolves an inventory id again under the session action
// lock and opens the exact regular file without following a leaf symlink.
func (m *CobrowseSessionManager) openSessionDownload(id, downloadID string) (*os.File, SessionDownload, error) {
	if len(downloadID) != 64 {
		return nil, SessionDownload{}, ErrDownloadUnavailable
	}
	files, err := m.ListSessionDownloads(id)
	if err != nil {
		return nil, SessionDownload{}, err
	}
	var entry SessionDownload
	found := false
	for _, file := range files {
		if file.ID == downloadID {
			entry, found = file, true
			break
		}
	}
	if !found {
		return nil, SessionDownload{}, ErrDownloadUnavailable
	}
	if entry.State != "completed" {
		return nil, SessionDownload{}, ErrDownloadIncomplete
	}
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return nil, SessionDownload{}, ErrNotStarted
	}
	dir, err := sessionDownloadsDir(s)
	if err != nil || !privateSessionDownloadsDir(dir) {
		return nil, SessionDownload{}, ErrDownloadUnavailable
	}
	d, err := os.Open(dir)
	if err != nil {
		return nil, SessionDownload{}, ErrDownloadUnavailable
	}
	defer d.Close()
	names, err := d.Readdirnames(maxSessionDownloads + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, SessionDownload{}, ErrDownloadUnavailable
	}
	if len(names) > maxSessionDownloads {
		return nil, SessionDownload{}, ErrDownloadUnavailable
	}
	for _, name := range names {
		if downloadFileID(id, name) != downloadID {
			continue
		}
		path := filepath.Join(dir, name)
		before, err := os.Lstat(path)
		if err != nil || !before.Mode().IsRegular() || strings.HasSuffix(name, ".crdownload") {
			return nil, SessionDownload{}, ErrDownloadUnavailable
		}
		file, err := openPrivateNoFollow(path)
		if err != nil {
			return nil, SessionDownload{}, ErrDownloadUnavailable
		}
		current, err := file.Stat()
		if err != nil || !current.Mode().IsRegular() || !os.SameFile(before, current) {
			file.Close()
			return nil, SessionDownload{}, ErrDownloadUnavailable
		}
		return file, entry, nil
	}
	return nil, SessionDownload{}, ErrDownloadUnavailable
}

func (m *CobrowseSessionManager) ReadSessionDownload(id, downloadID string) (SessionDownload, []byte, error) {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return SessionDownload{}, nil, ErrNotStarted
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	s.mu.Lock()
	handedOff := s.humanDrivingLocked()
	s.mu.Unlock()
	if handedOff {
		return SessionDownload{}, nil, ErrHandedOff
	}
	f, entry, err := m.openSessionDownload(id, downloadID)
	if err != nil {
		return SessionDownload{}, nil, err
	}
	defer f.Close()
	if entry.Size > MaxCobrowseDownloadReadBytes {
		return SessionDownload{}, nil, ErrDownloadTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxCobrowseDownloadReadBytes+1))
	if err != nil {
		return SessionDownload{}, nil, ErrDownloadUnavailable
	}
	if len(data) > MaxCobrowseDownloadReadBytes {
		return SessionDownload{}, nil, ErrDownloadTooLarge
	}
	if int64(len(data)) != entry.Size {
		return SessionDownload{}, nil, ErrDownloadUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.humanDrivingLocked() {
		return SessionDownload{}, nil, ErrHandedOff
	}
	return entry, data, nil
}

func (m *CobrowseSessionManager) DeleteSessionDownload(id, downloadID string) error {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return ErrNotStarted
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	s.mu.Lock()
	handedOff := s.humanDrivingLocked()
	s.mu.Unlock()
	if handedOff {
		return ErrHandedOff
	}
	f, _, err := m.openSessionDownload(id, downloadID)
	if err != nil {
		return err
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		return ErrDownloadUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.humanDrivingLocked() {
		return ErrHandedOff
	}
	if err := os.Remove(path); err != nil {
		return ErrDownloadUnavailable
	}
	return nil
}
