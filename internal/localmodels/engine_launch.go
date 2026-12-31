package localmodels

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"
)

// EngineLoadTimeout bounds one model load. A large model can take minutes
// to read into GPU memory, during which the engine's health check answers
// 503 while loading.
const EngineLoadTimeout = 30 * time.Minute

const engineLogTailBytes = 64 << 10

// EngineLaunchSpec is one engine start for the model host.
type EngineLaunchSpec struct {
	Server  string
	Model   string
	Alias   string
	KeyFile string
	Key     string
	// Progress, when set, receives the load progress in percent.
	Progress func(percent int)
}

// LaunchEngine starts the verified engine on a fresh loopback port, hidden
// and tied to this process (a kill-on-close job object on Windows), and
// returns once its health check passes.
func LaunchEngine(ctx context.Context, spec EngineLaunchSpec) (*RunningEngine, error) {
	if spec.Server == "" || spec.Key == "" {
		return nil, fmt.Errorf("invalid local engine launch settings")
	}
	port, err := pickEnginePort()
	if err != nil {
		return nil, err
	}
	args, err := WindowsEngineRunArgs(spec.Model, spec.Alias, spec.KeyFile, port)
	if err != nil {
		return nil, err
	}
	output := &tailBuffer{limit: engineLogTailBytes}
	// The process lifetime is owned by stop, not by ctx: ctx only bounds
	// the load.
	command := windowsEngineCommand(context.Background(), spec.Server, args...)
	command.Stdout = output
	command.Stderr = output
	hideEngineWindow(command)
	kill, release, err := startEngineConfined(command)
	if err != nil {
		return nil, fmt.Errorf("start local engine: %w", err)
	}
	exited := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		exited <- command.Wait()
		close(done)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			kill()
			<-done
			release()
		})
	}
	loading, loaded := context.WithCancel(ctx)
	defer loaded()
	if spec.Progress != nil {
		go func() {
			if waitEngineOwnsPort(loading, command.Process.Pid, port) {
				watchLoadProgress(loading, port, spec.Key, spec.Progress)
			}
		}()
	}
	if readyErr, _ := waitForWindowsEngine(ctx, port, exited, EngineLoadTimeout); readyErr != nil {
		stop()
		return nil, &EngineLaunchError{Err: readyErr, Log: output.String()}
	}
	// The host sends the key with every request from here on.
	if !engineOwnsPort(command.Process.Pid, port) {
		stop()
		return nil, &EngineLaunchError{
			Err: fmt.Errorf("local engine does not own its port %d", port), Log: output.String()}
	}
	return &RunningEngine{Port: port, Key: spec.Key, Done: done, Stop: stop, Log: output.String}, nil
}

// pickEnginePort is a variable so a test can hand out a port someone else holds.
var pickEnginePort = freeLoopbackPort

func freeLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if extra := len(b.data) - b.limit; extra > 0 {
		b.data = append(b.data[:0], b.data[extra:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}
