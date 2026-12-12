package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

const (
	storeFile    = "stream.db"
	statusSocket = "status.sock"

	// DefaultCheckInterval is how often the host re-reads the Streams
	// permission. The supervising worker checks on its own interval too.
	DefaultCheckInterval = 2 * time.Second

	maxStatusBytes = 8 << 20
)

// ErrStreamsDisabled is returned when the Streams permission is off at start
// or turns off while running. The caller exits without restarting.
var ErrStreamsDisabled = errors.New("the Streams permission is off on this node")

// ErrUnsupportedPlatform is returned on Windows.
var ErrUnsupportedPlatform = errors.New("the stream host is not supported on this platform")

// Config is everything Run needs. Identity, Settings and Allowed must come
// from the node's own configuration, never from a definition.
type Config struct {
	Dir           string
	Identity      Identity
	Settings      *config.StreamSettings
	Allowed       func() bool
	CheckInterval time.Duration
	Now           func() time.Time
	Logf          func(string, ...any)
	QueueSize     int
}

// HostStatus is the status socket's reply.
type HostStatus struct {
	PID       int            `json:"pid"`
	StartedAt time.Time      `json:"started_at"`
	Streams   []StreamStatus `json:"streams"`
	Refused   []Refusal      `json:"refused_definitions"`
}

// Run serves every valid definition in cfg.Dir until ctx ends or the Streams
// permission turns off. Each stream checkpoints on the way out.
func Run(ctx context.Context, cfg Config) error {
	if !platformSupported {
		return ErrUnsupportedPlatform
	}
	if cfg.Allowed == nil || !cfg.Allowed() {
		return ErrStreamsDisabled
	}
	if cfg.Settings == nil {
		return errors.New("stream settings are required")
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = DefaultCheckInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultQueueSize
	}
	if err := os.MkdirAll(cfg.Dir, 0700); err != nil {
		return fmt.Errorf("create stream directory: %w", err)
	}
	if err := os.Chmod(cfg.Dir, 0700); err != nil {
		return fmt.Errorf("restrict stream directory: %w", err)
	}
	store, err := OpenStore(filepath.Join(cfg.Dir, storeFile))
	if err != nil {
		return err
	}
	defer store.Close()
	dead := openDeadLetters(cfg.Dir)
	defer dead.close()

	defs, refused := LoadDefinitions(cfg.Dir, cfg.Identity, cfg.Settings)
	for _, r := range refused {
		cfg.Logf("[stream] definition %s refused: %s", r.File, r.Reason)
	}
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	var runners []*runner
	var wg sync.WaitGroup
	for _, d := range defs {
		r := &runner{def: d, identity: cfg.Identity, store: store, dead: dead, now: cfg.Now, logf: cfg.Logf, queue: cfg.QueueSize}
		runners = append(runners, r)
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.run(runCtx, cfg.Settings.SyslogSources)
		}()
	}
	started := cfg.Now()
	statusFn := func() HostStatus {
		s := HostStatus{PID: os.Getpid(), StartedAt: started, Streams: []StreamStatus{}, Refused: append([]Refusal{}, refused...)}
		for _, r := range runners {
			s.Streams = append(s.Streams, r.status())
		}
		return s
	}
	closeStatus, err := serveStatus(filepath.Join(cfg.Dir, statusSocket), statusFn)
	if err != nil {
		stop()
		wg.Wait()
		return err
	}
	defer closeStatus()

	ticker := time.NewTicker(cfg.CheckInterval)
	defer ticker.Stop()
	result := error(nil)
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-ticker.C:
			if !cfg.Allowed() {
				cfg.Logf("[stream] Streams permission is off; stopping")
				result = ErrStreamsDisabled
				break loop
			}
		}
	}
	stop()
	wg.Wait()
	return result
}

// serveStatus listens on an owner-only unix socket. Each connection gets one
// JSON status document and is closed; the socket accepts no input.
func serveStatus(path string, status func() HostStatus) (func(), error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("status socket path is occupied by a non-socket")
		}
		_ = os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on status socket: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("restrict status socket: %w", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
				_ = json.NewEncoder(c).Encode(status())
			}()
		}
	}()
	return func() {
		ln.Close()
		<-done
		_ = os.Remove(path)
	}, nil
}

// RequestStatus reads the running host's status from dir's status socket.
func RequestStatus(dir string) (HostStatus, error) {
	var s HostStatus
	c, err := net.DialTimeout("unix", filepath.Join(dir, statusSocket), 2*time.Second)
	if err != nil {
		return s, fmt.Errorf("the stream host is not running: %w", err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(io.LimitReader(c, maxStatusBytes))
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("decode stream status: %w", err)
	}
	return s, nil
}
