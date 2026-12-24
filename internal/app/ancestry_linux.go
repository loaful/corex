package app

import (
	"fmt"
	"os"
)

// processAncestors is this process and its ancestors, nearest first, read
// from /proc so a hook's fast path starts no subprocess.
func processAncestors() ([]proc, error) { return processAncestorsOf(os.Getpid()) }

// processAncestorsOf is pid and its ancestors, nearest first; with an error,
// those read before it.
func processAncestorsOf(pid int) ([]proc, error) {
	var procs []proc
	for pid > 1 && len(procs) < maxAncestors {
		st, err := readProcStat(pid)
		if err != nil {
			return procs, err
		}
		// comm does not name a runtime reliably here (node's is
		// "MainThread"), and /proc/<pid>/cmdline is one small read, so every
		// ancestor's argv is read.
		p := proc{PID: pid, Name: st.Name, Args: readProcArgs(pid)}
		procs = append(procs, p)
		pid = st.PPID
	}
	return procs, nil
}

func readProcArgs(pid int) []string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(b) == 0 {
		return nil
	}
	return parseProcCmdline(b)
}

// processStartTime is when pid started, in clock ticks after boot.
func processStartTime(pid int) (int64, error) {
	st, err := readProcStat(pid)
	return st.StartTime, err
}

func readProcStat(pid int) (procStat, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return procStat{}, err
	}
	st, err := parseProcStat(string(b))
	if err != nil {
		return procStat{}, fmt.Errorf("/proc/%d/stat: %w", pid, err)
	}
	return st, nil
}
