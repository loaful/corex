package app

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// processAncestors is this process and its ancestors, nearest first. It reads
// the kernel's process table with sysctl, so a hook's fast path starts no
// subprocess (about 80 µs for five levels).
func processAncestors() ([]proc, error) { return processAncestorsOf(os.Getpid()) }

// processAncestorsOf is pid and its ancestors, nearest first; with an error,
// those read before it.
func processAncestorsOf(pid int) ([]proc, error) {
	var procs []proc
	for pid > 1 && len(procs) < maxAncestors {
		k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			return procs, err
		}
		p := proc{PID: pid, Name: unix.ByteSliceToString(k.Proc.P_comm[:])}
		if isRuntimeProcess(p.Name) {
			p.Args = readProcArgs(pid)
		}
		procs = append(procs, p)
		pid = int(k.Eproc.Ppid)
	}
	return procs, nil
}

func readProcArgs(pid int) []string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) == 0 {
		return nil
	}
	return parseDarwinProcArgs2(b)
}

// processStartTime is when pid started, in microseconds of the Unix epoch:
// the same sysctl record processAncestors reads.
func processStartTime(pid int) (int64, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	t := k.Proc.P_starttime
	return int64(t.Sec)*1e6 + int64(t.Usec), nil
}

// processStartedAt is when pid started.
func processStartedAt(pid int) (time.Time, error) {
	us, err := processStartTime(pid)
	return time.UnixMicro(us), err
}
