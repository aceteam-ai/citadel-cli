package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// The worker and `citadel status` are separate processes. Keep a small local
// snapshot so the default worker (which has no HTTP status listener) can still
// report its actual subscribed queues. The PID prevents a previous worker's
// snapshot from being mistaken for the current lock holder.
const workerQueueMarkerFile = "worker_queues.json"

type workerQueueMarker struct {
	PID    int      `json:"pid"`
	Queues []string `json:"queues"`
}

func writeWorkerQueueMarker(dir string, pid int, queues []string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create queue snapshot directory: %w", err)
	}
	marker := workerQueueMarker{PID: pid, Queues: append([]string{}, queues...)}
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".worker_queues-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0644); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, workerQueueMarkerFile))
}

func readWorkerQueueMarker(dir string, holderPID int) ([]string, bool) {
	if holderPID <= 0 {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(dir, workerQueueMarkerFile))
	if err != nil || len(data) > 64*1024 {
		return nil, false
	}
	var marker workerQueueMarker
	if json.Unmarshal(data, &marker) != nil || marker.PID != holderPID || marker.Queues == nil {
		return nil, false
	}
	return marker.Queues, true
}

// apiWorkerQueueReporter keeps the Control Center's queue snapshot in step
// with the same API source that its consume loop uses. It serializes updates
// so a slower disk write cannot replace a newer membership snapshot.
type apiWorkerQueueReporter struct {
	mu      sync.Mutex
	source  *worker.APISource
	dir     string
	pid     int
	onError func(error)
}

func (r *apiWorkerQueueReporter) refreshLocked() {
	if err := writeWorkerQueueMarker(r.dir, r.pid, r.source.QueueNames()); err != nil && r.onError != nil {
		r.onError(err)
	}
}

func (r *apiWorkerQueueReporter) Refresh() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
}

func (r *apiWorkerQueueReporter) AddQueue(queue string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.source.AddQueue(queue)
	r.refreshLocked()
}

func (r *apiWorkerQueueReporter) RemoveQueue(queue string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.source.RemoveQueue(queue); err != nil {
		return err
	}
	r.refreshLocked()
	return nil
}
