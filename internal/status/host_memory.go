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
}

type swapPageCounters struct{ in, out uint64 }
type cpuIOCounters struct{ total, iowait uint64 }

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
		}
	}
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
			if i == 5 {
				result.iowait = value
			}
		}
		return result, result.total >= result.iowait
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
