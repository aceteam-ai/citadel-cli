//go:build !linux

package status

import "errors"

func nativeMemoryCgroupObservation() (*memoryCgroupObservation, error) {
	return nil, errors.New("cgroup v2 telemetry is unavailable")
}
