package network

import "path/filepath"

// MemoryCgroupsStateDir returns the directory where worker memory telemetry
// persists its event watermarks. It lives next to, but outside, the network
// state directory, so the watermark file's presence can never make cleared
// mesh identity state look present. Workers and tests derive the path from
// here so the two cannot drift apart.
func MemoryCgroupsStateDir() string {
	return filepath.Join(GetNodeConfigDir(), "memory-cgroups")
}
