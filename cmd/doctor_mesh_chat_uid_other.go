//go:build !linux

package cmd

import "errors"

func processOwnerUID(int) (uint32, bool) { return 0, false }

func fileOwnerUID(string) (uint32, error) { return 0, errors.New("owner not available") }
