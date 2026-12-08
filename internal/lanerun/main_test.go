package lanerun

import (
	"os"
	"testing"
)

// sharedGoCache is one Go build cache for every scoring fixture in this
// package run, so the race-instrumented standard library is built once.
var sharedGoCache string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lanerun-gocache-")
	if err != nil {
		panic(err)
	}
	sharedGoCache = dir
	code := m.Run()
	_ = removeAll(dir)
	os.Exit(code)
}
