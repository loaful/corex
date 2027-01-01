package app

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// processAncestorsOf is pid and its ancestors, nearest first, read from /proc
// so a hook's fast path starts no subprocess; with an error, those read before it.
func processAncestorsOf(pid int) ([]proc, error) { return processAncestorsUntil(pid, 0) }

func processAncestorsUntil(pid, stopPID int) ([]proc, error) {
	var procs []proc
	for pid > 1 && len(procs) < maxAncestors {
		st, err := readProcStat(pid)
		if err != nil {
			return procs, err
		}
		// comm does not name a runtime reliably here (node's is "MainThread",
		// and process.title rewrites both comm and cmdline), so read both
		// /proc/<pid>/exe (immutable executable path) and /proc/<pid>/cmdline.
		exe, exeUnreadable := readProcExe(pid)
		p := proc{PID: pid, Name: st.Name, Exe: exe, ExeUnreadable: exeUnreadable, Args: readProcArgs(pid)}
		procs = append(procs, p)
		if stopPID > 0 && pid == stopPID {
			break
		}
		pid = st.PPID
	}
	return procs, nil
}

// processChildrenOf is the processes whose parent is pid.
func processChildrenOf(pid int) ([]proc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []proc
	for _, en := range entries {
		child, err := strconv.Atoi(en.Name())
		if err != nil {
			continue
		}
		// One that ended since the listing is no child any more.
		if st, err := readProcStat(child); err == nil && st.PPID == pid {
			out = append(out, proc{PID: child, Name: st.Name})
		}
	}
	return out, nil
}

func readProcArgs(pid int) []string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(b) == 0 {
		return nil
	}
	return parseProcCmdline(b)
}

func readProcExe(pid int) (string, bool) {
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", true
	}
	return exe, false
}

// processStartTime is when pid started, in clock ticks after boot.
func processStartTime(pid int) (int64, error) {
	st, err := readProcStat(pid)
	return st.StartTime, err
}

// processStartedAt is when pid started: its clock ticks after the boot time
// /proc/stat names. The kernel reports ticks to programs at 100 a second.
func processStartedAt(pid int) (time.Time, error) {
	ticks, err := processStartTime(pid)
	if err != nil {
		return time.Time{}, err
	}
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return time.Unix(boot, 0).Add(time.Duration(ticks) * 10 * time.Millisecond), err
		}
	}
	return time.Time{}, fmt.Errorf("/proc/stat names no boot time")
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
