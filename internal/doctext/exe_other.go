//go:build !linux

package doctext

import "os"

func selfExe() (string, error) { return os.Executable() }
