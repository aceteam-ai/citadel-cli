package bench

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GPUSample is one GPU's reading from nvidia-smi.
type GPUSample struct {
	Index    int
	Name     string
	Driver   string
	UsedMiB  int
	TotalMiB int
}

// GPUQuery reads every visible GPU. It returns an error when nvidia-smi is
// absent or fails; the harness then reports GPU facts as unavailable rather than
// as zero.
type GPUQuery func(ctx context.Context) ([]GPUSample, error)

// GPUInfo identifies the hardware a result came from.
type GPUInfo struct {
	Names    []string `json:"names"`
	Driver   string   `json:"driver"`
	TotalMiB int      `json:"total_mib"`
}

// VRAMStats is the memory seen on the GPU(s) while one engine ran, from
// periodic nvidia-smi samples. Memory is the whole device's, not the engine
// container's: anything else on the GPU counts too, and vLLM reserves its
// configured fraction up front, so Peak mostly reflects that setting.
type VRAMStats struct {
	// BaselineUsedMiB is the reading just before the engine was started (or,
	// against an already-running engine, before the first page).
	BaselineUsedMiB int `json:"baseline_used_mib"`
	PeakUsedMiB     int `json:"peak_used_mib"`
	// DeltaMiB is Peak - Baseline, never negative.
	DeltaMiB   int `json:"delta_mib"`
	Samples    int `json:"samples"`
	IntervalMS int `json:"interval_ms"`
}

// QueryNvidiaSMI returns the production GPUQuery. gpuIndex < 0 reads all GPUs.
// The binary is found on PATH at call time.
func QueryNvidiaSMI(gpuIndex int) GPUQuery {
	return func(ctx context.Context) ([]GPUSample, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		args := []string{"--query-gpu=index,name,driver_version,memory.used,memory.total", "--format=csv,noheader,nounits"}
		if gpuIndex >= 0 {
			args = append([]string{"-i", strconv.Itoa(gpuIndex)}, args...)
		}
		cmd := exec.CommandContext(ctx, "nvidia-smi", args...)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("nvidia-smi: %w", err)
		}
		return ParseNvidiaSMI(stdout.Bytes())
	}
}

// ParseNvidiaSMI parses `--format=csv,noheader,nounits` output for the query
// index,name,driver_version,memory.used,memory.total.
func ParseNvidiaSMI(out []byte) ([]GPUSample, error) {
	var samples []GPUSample
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 5 {
			return nil, fmt.Errorf("nvidia-smi: unexpected line with %d fields", len(f))
		}
		// A name may contain a comma; the other four fields are fixed at the ends.
		n := len(f)
		idx, err1 := strconv.Atoi(strings.TrimSpace(f[0]))
		used, err2 := strconv.Atoi(strings.TrimSpace(f[n-2]))
		total, err3 := strconv.Atoi(strings.TrimSpace(f[n-1]))
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, errors.New("nvidia-smi: unreadable numbers in output")
		}
		samples = append(samples, GPUSample{
			Index:    idx,
			Name:     strings.TrimSpace(strings.Join(f[1:n-3], ",")),
			Driver:   strings.TrimSpace(f[n-3]),
			UsedMiB:  used,
			TotalMiB: total,
		})
	}
	if len(samples) == 0 {
		return nil, errors.New("nvidia-smi: no GPUs reported")
	}
	return samples, nil
}

// InfoFrom summarizes samples as GPUInfo.
func InfoFrom(samples []GPUSample) *GPUInfo {
	if len(samples) == 0 {
		return nil
	}
	info := &GPUInfo{Driver: samples[0].Driver}
	for _, s := range samples {
		info.Names = append(info.Names, s.Name)
		info.TotalMiB += s.TotalMiB
	}
	return info
}

func usedMiB(samples []GPUSample) int {
	var n int
	for _, s := range samples {
		n += s.UsedMiB
	}
	return n
}

// vramSampler polls a GPUQuery until stopped.
type vramSampler struct {
	cancel   context.CancelFunc
	done     chan struct{}
	interval time.Duration

	mu       sync.Mutex
	baseline int
	peak     int
	n        int
}

// startVRAMSampler takes one synchronous baseline reading and then samples
// every interval in the background. It returns nil when query is nil or the
// baseline read fails: with no reading there are no VRAM facts to report.
func startVRAMSampler(ctx context.Context, query GPUQuery, interval time.Duration) *vramSampler {
	if query == nil {
		return nil
	}
	first, err := query(ctx)
	if err != nil {
		return nil
	}
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	sctx, cancel := context.WithCancel(ctx)
	s := &vramSampler{cancel: cancel, done: make(chan struct{}), interval: interval}
	s.baseline = usedMiB(first)
	s.peak, s.n = s.baseline, 1
	go func() {
		defer close(s.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-t.C:
				samples, err := query(sctx)
				if err != nil {
					continue
				}
				u := usedMiB(samples)
				s.mu.Lock()
				s.n++
				if u > s.peak {
					s.peak = u
				}
				s.mu.Unlock()
			}
		}
	}()
	return s
}

// stop ends sampling, takes one last reading so the end state is included, and
// returns the stats.
func (s *vramSampler) stop(ctx context.Context, query GPUQuery) *VRAMStats {
	if s == nil {
		return nil
	}
	s.cancel()
	<-s.done
	if samples, err := query(ctx); err == nil {
		s.mu.Lock()
		s.n++
		if u := usedMiB(samples); u > s.peak {
			s.peak = u
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return &VRAMStats{
		BaselineUsedMiB: s.baseline,
		PeakUsedMiB:     s.peak,
		DeltaMiB:        max(s.peak-s.baseline, 0),
		Samples:         s.n,
		IntervalMS:      int(s.interval / time.Millisecond),
	}
}
