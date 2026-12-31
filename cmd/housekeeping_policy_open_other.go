//go:build !linux && !darwin

package cmd

import "os"

func openHousekeepingPolicy(path string) (*os.File, error) { return os.Open(path) }

// Without POSIX owners or mode bits there is no owner rule to apply here.
func housekeepingPolicyTrusted(info os.FileInfo) bool { return info.Mode().IsRegular() }
