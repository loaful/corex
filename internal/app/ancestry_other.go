//go:build !darwin && !linux

package app

import (
	"fmt"
	"runtime"
	"time"
)

func processAncestorsOf(int) ([]proc, error) { return processAncestorsUntil(0, 0) }

func processAncestorsUntil(int, int) ([]proc, error) {
	return nil, fmt.Errorf("reading process ancestry is not supported on %s", runtime.GOOS)
}

func processChildrenOf(int) ([]proc, error) {
	return nil, fmt.Errorf("reading a process's children is not supported on %s", runtime.GOOS)
}

func processStartTime(int) (int64, error) {
	return 0, fmt.Errorf("reading a process's start time is not supported on %s", runtime.GOOS)
}

func readProcArgs(int) []string { return nil }

func processStartedAt(int) (time.Time, error) {
	return time.Time{}, fmt.Errorf("reading a process's start time is not supported on %s", runtime.GOOS)
}
