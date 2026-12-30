package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

type mediaToolsDeps struct {
	look func(string) (string, error)
	run  func(context.Context, string, []string) (videoComposeCommandOutput, error)
}

func liveMediaToolsDeps() mediaToolsDeps {
	return mediaToolsDeps{look: exec.LookPath, run: runVideoComposeCommand}
}

func mediaIntParam(m map[string]any, key string, fallback, min, max int) (int, error) {
	v, present := m[key]
	if !present {
		return fallback, nil
	}
	number, ok := v.(json.Number)
	n, err := number.Float64()
	if !ok || err != nil || n < float64(min) || n > float64(max) || n != float64(int(n)) {
		return 0, fmt.Errorf("%s must be an integer in [%d,%d]", key, min, max)
	}
	return int(n), nil
}

func mediaOutputFile(path string, max int64) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > max {
		return fmt.Errorf("missing, empty or oversized media output %s", filepath.Base(path))
	}
	return nil
}
