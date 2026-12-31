package cirunner

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// GuardThermal is the pause-reason guard name for the thermal guard.
const GuardThermal = "thermal"

// ThermalSensorUnavailable is the reading reported when a required CPU
// sensor cannot be read.
const ThermalSensorUnavailable = "sensor_unavailable"

// thermalResumeReadings is how many consecutive readings below the resume
// threshold a paused node needs before it offers slots again.
const thermalResumeReadings = 2

// ThermalGuard is the parsed thermal block of the policy. A zero max turns
// that sensor's guard off.
type ThermalGuard struct {
	CPUMax    int
	CPUResume int
	GPUMax    int
	GPUResume int
	Required  bool
}

// ThermalReading is one sample. A nil field means the sensor gave no
// reading this pass; it is never treated as cool.
type ThermalReading struct {
	CPUCelsius *float64
	GPUCelsius *float64
}

// PauseReason says why a guard holds the role, with the reading behind it.
type PauseReason struct {
	Guard   string
	Reading string
	Since   time.Time
}

func validThermalPair(max, resume int) bool {
	if max == 0 && resume == 0 {
		return true
	}
	return max >= 40 && max <= 110 && resume >= 20 && resume < max
}

func (g *ThermalGuard) validate() error {
	if !validThermalPair(g.CPUMax, g.CPUResume) || !validThermalPair(g.GPUMax, g.GPUResume) {
		return fmt.Errorf("ci-runner policy: invalid thermal thresholds")
	}
	if g.Required && g.CPUMax == 0 {
		return fmt.Errorf("ci-runner policy: thermal required needs cpu_max_c")
	}
	return nil
}

// thermalState is the guard's hysteresis memory across controller passes.
type thermalState struct {
	paused   bool
	since    time.Time
	reading  string
	coolRuns int
	// tripped names the sensors that caused the pause; each must give a
	// reading below its resume threshold before the pause lifts.
	tripped map[string]bool
}

type thermalVerdict struct {
	// refuse means the required sensor is missing: the role is not offered.
	refuse bool
	// paused means no new slot is armed and idle slots are retired; busy
	// slots finish their job.
	paused bool
	reason *PauseReason
}

func formatCelsius(name string, v float64) string {
	return fmt.Sprintf("%s %.0fC", name, v)
}

// evaluate applies one reading. It acts only on concrete readings: a hot
// sensor pauses, and the pause lifts after consecutive readings in which
// every present guarded sensor is below its resume threshold and every
// sensor that tripped the pause gave such a reading. A missing reading never
// counts as cool for a sensor that tripped, and never trips one that did not
// (a GPU guard on a node without a GPU stays inert).
func (s *thermalState) evaluate(g *ThermalGuard, r ThermalReading, now time.Time) thermalVerdict {
	if g == nil || (g.CPUMax == 0 && g.GPUMax == 0) {
		*s = thermalState{}
		return thermalVerdict{}
	}
	if g.Required && r.CPUCelsius == nil {
		*s = thermalState{}
		return thermalVerdict{refuse: true, reason: &PauseReason{Guard: GuardThermal, Reading: ThermalSensorUnavailable, Since: now}}
	}
	var hot []string
	cool := true
	check := func(name string, v *float64, max, resume int) {
		if max == 0 {
			return
		}
		if v == nil {
			if s.tripped[name] {
				cool = false
			}
			return
		}
		if *v >= float64(max) {
			hot = append(hot, formatCelsius(name, *v))
			if s.tripped == nil {
				s.tripped = map[string]bool{}
			}
			s.tripped[name] = true
		}
		if *v >= float64(resume) {
			cool = false
		}
	}
	check("cpu", r.CPUCelsius, g.CPUMax, g.CPUResume)
	check("gpu", r.GPUCelsius, g.GPUMax, g.GPUResume)

	if len(hot) > 0 {
		if !s.paused {
			s.since = now
		}
		s.paused = true
		s.coolRuns = 0
		s.reading = strings.Join(hot, ", ")
	} else if s.paused {
		if cool {
			s.coolRuns++
		} else {
			s.coolRuns = 0
		}
		if s.coolRuns >= thermalResumeReadings {
			*s = thermalState{}
		}
	}
	if !s.paused {
		return thermalVerdict{}
	}
	return thermalVerdict{paused: true, reason: &PauseReason{Guard: GuardThermal, Reading: s.reading, Since: s.since}}
}

// cpuPackageSensorNames are the hwmon drivers whose temp1 is the CPU package
// (Intel coretemp "Package id 0", AMD k10temp and zenpower Tctl).
var cpuPackageSensorNames = map[string]bool{"coretemp": true, "k10temp": true, "zenpower": true}

// ReadCPUPackageTemp reads the CPU package temperature under sysRoot
// (normally "/sys"): the x86_pkg_temp thermal zone first, then a CPU hwmon
// driver's temp1. ok is false when no such sensor gives a plausible value.
func ReadCPUPackageTemp(sysRoot string) (celsius float64, ok bool) {
	zones, _ := filepath.Glob(filepath.Join(sysRoot, "class", "thermal", "thermal_zone*"))
	for _, z := range zones {
		if readTrimmed(filepath.Join(z, "type")) != "x86_pkg_temp" {
			continue
		}
		if v, ok := readMilliCelsius(filepath.Join(z, "temp")); ok {
			return v, true
		}
	}
	mons, _ := filepath.Glob(filepath.Join(sysRoot, "class", "hwmon", "hwmon*"))
	for _, m := range mons {
		if !cpuPackageSensorNames[readTrimmed(filepath.Join(m, "name"))] {
			continue
		}
		if v, ok := readMilliCelsius(filepath.Join(m, "temp1_input")); ok {
			return v, true
		}
	}
	return 0, false
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 256 {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readMilliCelsius(path string) (float64, bool) {
	n, err := strconv.ParseInt(readTrimmed(path), 10, 64)
	if err != nil {
		return 0, false
	}
	v := float64(n) / 1000
	if v <= 0 || v > 150 {
		return 0, false
	}
	return v, true
}
