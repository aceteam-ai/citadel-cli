package status

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const hostMemoryReadLimit = 64 * 1024

type hostMemoryProbes struct {
	read     func(string) ([]byte, error)
	now      func() time.Time
	pageSize int
}

type hostMemorySampler struct {
	mu     sync.Mutex
	swap   swapPageCounters
	swapAt time.Time
	cpu    cpuIOCounters
	cpuAt  time.Time
	// cpuHistory holds a few earlier /proc/stat samples for the interval CPU
	// share, so an extra collection (a local status request) just before a
	// heartbeat cannot shrink the heartbeat's window to a short glimpse.
	cpuHistory []cpuStatSample
}

type swapPageCounters struct{ in, out uint64 }
type cpuIOCounters struct{ total, idle, iowait uint64 }

type cpuStatSample struct {
	at       time.Time
	counters cpuIOCounters
}

// Interval CPU window bounds. The share is computed against the newest earlier
// sample at least cpuIntervalMinWindow old, so the 30 s heartbeat normally
// covers the whole time since the previous heartbeat. Samples older than
// cpuIntervalMaxWindow are dropped, and a new sample is kept only when the
// last kept one is cpuIntervalSampleGap old, which bounds the history.
const (
	cpuIntervalMinWindow = 25 * time.Second
	cpuIntervalMaxWindow = 2 * time.Minute
	cpuIntervalSampleGap = 5 * time.Second
	cpuIntervalMaxKept   = 32
)

// Each optional source is independent. A missing or malformed read omits only
// its own fields and never substitutes a healthy zero in the heartbeat.
func collectHostMemoryMetrics(out *SystemMetrics, state *hostMemorySampler, p hostMemoryProbes) {
	if p.read == nil {
		return
	}
	if out.Load1 != nil {
		value := *out.Load1
		out.Load1Backend = &value
	}
	if raw, err := p.read("/proc/meminfo"); err == nil {
		out.SwapUsedGB, out.SwapTotalGB = parseHostSwapMemory(raw)
	}
	if raw, err := p.read("/proc/pressure/memory"); err == nil {
		out.PSIMemorySomeAvg10, out.PSIMemoryFullAvg10 = parseHostMemoryPSI(raw)
	}
	if p.now == nil {
		return
	}
	now := p.now()
	state.mu.Lock()
	defer state.mu.Unlock()
	if raw, err := p.read("/proc/vmstat"); err == nil && p.pageSize > 0 {
		if counters, ok := parseHostSwapPages(raw); ok {
			if !state.swapAt.IsZero() && now.After(state.swapAt) && counters.in >= state.swap.in && counters.out >= state.swap.out {
				seconds := now.Sub(state.swapAt).Seconds()
				in := float64(counters.in-state.swap.in) * float64(p.pageSize) / 1024 / seconds
				outRate := float64(counters.out-state.swap.out) * float64(p.pageSize) / 1024 / seconds
				if validCapacityNumber(in) && validCapacityNumber(outRate) {
					out.SwapInKBps, out.SwapOutKBps = &in, &outRate
				}
			}
			state.swap, state.swapAt = counters, now
		}
	}
	if raw, err := p.read("/proc/stat"); err == nil {
		if counters, ok := parseHostCPUIOWait(raw); ok {
			if !state.cpuAt.IsZero() && counters.total > state.cpu.total && counters.iowait >= state.cpu.iowait {
				percent := 100 * float64(counters.iowait-state.cpu.iowait) / float64(counters.total-state.cpu.total)
				if validCapacityNumber(percent) && percent <= 100 {
					out.CPUIOWaitPercent = &percent
				}
			}
			state.cpu, state.cpuAt = counters, now
			out.CPUPercentInterval = state.intervalCPUPercent(counters, now)
		}
	}
}

// intervalCPUPercent returns the busy share of all CPUs between an earlier
// sample and now, then records the current sample. Busy excludes idle and
// iowait, matching the instantaneous cpu_percent. It returns nil when no
// earlier sample falls inside the window or the counters went backwards.
// The caller holds state.mu.
func (state *hostMemorySampler) intervalCPUPercent(counters cpuIOCounters, now time.Time) *float64 {
	kept := state.cpuHistory[:0]
	for _, sample := range state.cpuHistory {
		age := now.Sub(sample.at)
		// A sample from the future means the clock moved back; drop it.
		if age >= 0 && age <= cpuIntervalMaxWindow {
			kept = append(kept, sample)
		}
	}
	state.cpuHistory = kept

	var result *float64
	for i := len(kept) - 1; i >= 0; i-- {
		prev := kept[i]
		if now.Sub(prev.at) < cpuIntervalMinWindow {
			continue
		}
		if counters.total <= prev.counters.total || counters.idle < prev.counters.idle || counters.iowait < prev.counters.iowait {
			break
		}
		total := counters.total - prev.counters.total
		waiting := (counters.idle - prev.counters.idle) + (counters.iowait - prev.counters.iowait)
		if waiting > total {
			break
		}
		percent := 100 * float64(total-waiting) / float64(total)
		if validCapacityNumber(percent) && percent <= 100 {
			result = &percent
		}
		break
	}

	if n := len(state.cpuHistory); n == 0 || now.Sub(state.cpuHistory[n-1].at) >= cpuIntervalSampleGap {
		state.cpuHistory = append(state.cpuHistory, cpuStatSample{at: now, counters: counters})
		if extra := len(state.cpuHistory) - cpuIntervalMaxKept; extra > 0 {
			state.cpuHistory = append(state.cpuHistory[:0], state.cpuHistory[extra:]...)
		}
	}
	return result
}

func parseHostSwapMemory(raw []byte) (used, total *float64) {
	if len(raw) > hostMemoryReadLimit {
		return nil, nil
	}
	values := map[string]uint64{}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "SwapTotal:" && fields[0] != "SwapFree:" {
			continue
		}
		if len(fields) != 3 || fields[2] != "kB" {
			return nil, nil
		}
		if _, exists := values[fields[0]]; exists {
			return nil, nil
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return nil, nil
		}
		values[fields[0]] = value
	}
	totalKB, hasTotal := values["SwapTotal:"]
	freeKB, hasFree := values["SwapFree:"]
	if !hasTotal || !hasFree || freeKB > totalKB {
		return nil, nil
	}
	totalValue := float64(totalKB) / (1024 * 1024)
	usedValue := float64(totalKB-freeKB) / (1024 * 1024)
	return &usedValue, &totalValue
}

func parseHostSwapPages(raw []byte) (swapPageCounters, bool) {
	var result swapPageCounters
	if len(raw) > hostMemoryReadLimit {
		return result, false
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "pswpin" && fields[0] != "pswpout" {
			continue
		}
		if len(fields) != 2 || seen[fields[0]] {
			return result, false
		}
		seen[fields[0]] = true
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return result, false
		}
		if fields[0] == "pswpin" {
			result.in = value
		} else {
			result.out = value
		}
	}
	return result, seen["pswpin"] && seen["pswpout"]
}

func parseHostCPUIOWait(raw []byte) (cpuIOCounters, bool) {
	var result cpuIOCounters
	if len(raw) > hostMemoryReadLimit {
		return result, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "cpu" {
			continue
		}
		if len(fields) < 9 {
			return result, false
		}
		// Guest and guest_nice are already included in user and nice.
		for i := 1; i < len(fields) && i <= 8; i++ {
			value, err := strconv.ParseUint(fields[i], 10, 64)
			if err != nil || result.total > math.MaxUint64-value {
				return cpuIOCounters{}, false
			}
			result.total += value
			switch i {
			case 4:
				result.idle = value
			case 5:
				result.iowait = value
			}
		}
		return result, result.total >= result.idle+result.iowait
	}
	return result, false
}

func parseHostMemoryPSI(raw []byte) (some, full *float64) {
	if len(raw) > capacityReadLimit {
		return nil, nil
	}
	values := map[string]*float64{}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "some" && fields[0] != "full" {
			continue
		}
		kind := fields[0]
		if seen[kind] {
			values[kind] = nil
			continue
		}
		seen[kind] = true
		found := false
		for _, field := range fields[1:] {
			key, text, ok := strings.Cut(field, "=")
			if !ok || key != "avg10" {
				continue
			}
			if found {
				values[kind] = nil
				break
			}
			found = true
			value, err := strconv.ParseFloat(text, 64)
			if err == nil && validCapacityNumber(value) && value <= 100 {
				values[kind] = &value
			}
		}
	}
	return values["some"], values["full"]
}
