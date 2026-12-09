//go:build !linux && !darwin

package cmd

import "os"

func openHousekeepingPolicy(path string) (*os.File, error) { return os.Open(path) }
