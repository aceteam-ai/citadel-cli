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

// HeavySlotsDir returns the directory holding this host's heavy slot locks and
// heavy run journal (citadel-cli#2181). It is machine-convergent, so a heavy
// run started from any shell and the worker heartbeat agree on it.
func HeavySlotsDir() string {
	return filepath.Join(GetNodeConfigDir(), "heavy-slots")
}
