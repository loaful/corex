package app

import (
	"os"
	"path/filepath"
	"strings"
)

// Executable finds the running corex, which SelfPath resolves. It is a
// variable because in a test the running file is the test binary: started as
// corex, that would run the tests again.
var Executable = os.Executable

// SelfPath is the path hooks and wakers run this binary by. It is the
// symlink-free file, except under Homebrew: there the real file lives in a
// versioned Cellar directory that `brew upgrade` deletes, so the stable
// <prefix>/opt/<formula>/bin path is used instead, in the hooks and in the
// injector wrapper wakers run (see Env.injector).
func SelfPath() (string, error) {
	exe, err := Executable()
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return stablePath(real), nil
}

// stablePath maps <prefix>/Cellar/<formula>/<version>/bin/<file> to
// <prefix>/opt/<formula>/bin/<file> when that path leads to the same file.
func stablePath(real string) string {
	parts := strings.Split(filepath.ToSlash(real), "/")
	for i := len(parts) - 5; i >= 0; i-- {
		if parts[i] != "Cellar" || parts[i+3] != "bin" || i+5 != len(parts) {
			continue
		}
		prefix := filepath.FromSlash(strings.Join(parts[:i], "/"))
		opt := filepath.Join(prefix, "opt", parts[i+1], "bin", parts[i+4])
		if resolved, err := filepath.EvalSymlinks(opt); err == nil && resolved == real {
			return opt
		}
		return real
	}
	return real
}

const bareAdapterCmd = "corex"

// noticeCmd is the command name a mail sentence tells an agent to run (S7):
// the bare "corex" only when LookPath in this process's PATH resolves
// that name to the same file as e.SelfBin (including symlinks to the same file,
// such as Homebrew's opt/bin and bin links); otherwise the absolute e.SelfBin.
func (e Env) noticeCmd() string {
	return resolveNoticeCmd(e.SelfBin, e.LookPath)
}

func resolveNoticeCmd(selfBin string, lookPath func(string) (string, error)) string {
	if selfBin == "" || lookPath == nil {
		return selfBin
	}
	found, err := lookPath(bareAdapterCmd)
	if err != nil {
		return selfBin
	}
	a, err := os.Stat(found)
	if err != nil {
		return selfBin
	}
	b, err := os.Stat(selfBin)
	if err != nil {
		return selfBin
	}
	if os.SameFile(a, b) {
		return bareAdapterCmd
	}
	return selfBin
}
