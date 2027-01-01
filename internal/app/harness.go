package app

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/loaful/corex/internal/core"
)

// Which processes are agent harnesses, as the process tree shows them. A
// harness that runs a command is found whether or not a hook adopted it or a
// session variable names it (whoRuns, nestedHarness): `env -i sh -c …` from a
// harness's tool shell runs under that harness still, and so does a command of
// one a script runtime hosts (`node …/pi-coding-agent/…/cli.js`, npm's claude
// or codex), read from its argv. A harness this process started is no
// ancestor, so a program that runs one (Her's bridge) is none.

// isRuntimeProcess reports whether name is a script runtime or wrapper whose
// argv may name a hosted agent harness (for example `node /usr/local/bin/pi`
// or `node .../claude-code/cli.js`).
func isRuntimeProcess(name string) bool {
	switch strings.TrimPrefix(name, "-") {
	case "node", "nodejs", "bun", "deno", "tsx", "npx", "bunx", "env":
		return true
	}
	return false
}

// procExeBase returns the executable basename of a kernel exe path (stripping
// Linux's " (deleted)" suffix for binaries replaced while running).
func procExeBase(exe string) string {
	if exe == "" {
		return ""
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	return strings.TrimPrefix(path.Base(filepath.ToSlash(exe)), "-")
}

// runtimeProcName reports the script runtime or wrapper name p executes, if
// any. Invocation names (Name, then argv[0]) are checked before the kernel
// executable path Exe so symlinked wrappers such as Linux bunx (comm="bunx",
// exe="/usr/local/bin/bun") keep their own argv parser; Exe is the fallback
// when process.title overwrote comm and argv[0] (or Linux node kept comm
// "MainThread").
func runtimeProcName(p proc) (string, bool) {
	name := strings.TrimPrefix(p.Name, "-")
	if isRuntimeProcess(name) {
		return name, true
	}
	if len(p.Args) > 0 {
		name = strings.TrimPrefix(path.Base(filepath.ToSlash(p.Args[0])), "-")
		if isRuntimeProcess(name) {
			return name, true
		}
	}
	if exe := procExeBase(p.Exe); isRuntimeProcess(exe) {
		return exe, true
	}
	return "", false
}

// harnessProcess reports whether p is an agent harness: either its process
// name is a harness kind (core.Kinds), or it is a script runtime/wrapper
// executing a harness entrypoint.
func harnessProcess(p proc) bool {
	_, ok := harnessKind(p)
	return ok
}

// harnessKind returns the harness kind p runs, if any. A script runtime that
// overwrote its argv[0] via process.title (for example Node.js keeping
// P_comm == "node" while kern.procargs2 argv becomes ["pi", "", ...]) is
// identified by its argv[0] basename when it matches a known harness kind.
func harnessKind(p proc) (core.Kind, bool) {
	name := strings.TrimPrefix(p.Name, "-")
	if slices.Contains(core.Kinds(), core.Kind(name)) {
		return core.Kind(name), true
	}
	runtime, ok := runtimeProcName(p)
	if !ok {
		if p.Name == "MainThread" && len(p.Args) > 0 {
			return harnessArg0Kind(p.Args[0])
		}
		return "", false
	}
	if len(p.Args) > 0 {
		if kind, ok := harnessArg0Kind(p.Args[0]); ok {
			return kind, true
		}
	}
	if len(p.Args) < 2 {
		return "", false
	}
	return harnessInRuntimeArgs(runtime, p.Args[1:])
}

// harnessArg0Kind matches an overwritten runtime argv[0] (process.title) only
// when the whole string is either an exact harness kind (for example "pi" or
// "-pi") or a clean executable path to one ("/usr/local/bin/pi", "./pi",
// "../bin/pi"). Arbitrary prose containing a slash (for example "queue worker
// for /tmp/pi") or a directory path ("/tmp/pi/") is never matched.
func harnessArg0Kind(arg0 string) (core.Kind, bool) {
	if arg0 == "" || strings.HasSuffix(arg0, "/") || strings.ContainsRune(arg0, '\\') {
		return "", false
	}
	if strings.IndexFunc(arg0, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", false
	}
	if !strings.ContainsRune(arg0, '/') {
		base := strings.TrimPrefix(arg0, "-")
		if slices.Contains(core.Kinds(), core.Kind(base)) {
			return core.Kind(base), true
		}
		return "", false
	}
	if !strings.HasPrefix(arg0, "/") && !strings.HasPrefix(arg0, "./") && !strings.HasPrefix(arg0, "../") {
		return "", false
	}
	base := path.Base(arg0)
	if slices.Contains(core.Kinds(), core.Kind(base)) {
		return core.Kind(base), true
	}
	return "", false
}

func harnessInRuntimeArgs(runtime string, args []string) (core.Kind, bool) {
	switch runtime {
	case "env":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 < len(args) {
					return harnessInCommand(args[i+1], args[i+2:])
				}
				return "", false
			}
			if a == "-u" || a == "-C" || a == "--unset" || a == "--chdir" {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
				continue
			}
			return harnessInCommand(a, args[i+1:])
		}
		return "", false
	case "npx", "bunx":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 < len(args) {
					return harnessFromPathOrPkg(args[i+1])
				}
				return "", false
			}
			if a == "-p" || a == "--package" || a == "-c" || a == "--call" {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			return harnessFromPathOrPkg(a)
		}
		return "", false
	default:
		// node, nodejs, bun, deno, tsx: find the first script entrypoint arg,
		// skipping runtime flags (and their values) without matching trailing
		// arguments passed to a non-harness script (such as a bridge).
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 < len(args) {
					return harnessFromPathOrPkg(args[i+1])
				}
				return "", false
			}
			if a == "-e" || a == "--eval" || a == "-p" || a == "--print" {
				return "", false
			}
			if runtimeFlagTakesValue(a) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			return harnessFromPathOrPkg(a)
		}
		return "", false
	}
}

func harnessInCommand(cmd string, rest []string) (core.Kind, bool) {
	base := strings.TrimPrefix(filepath.Base(cmd), "-")
	if slices.Contains(core.Kinds(), core.Kind(base)) {
		return core.Kind(base), true
	}
	if isRuntimeProcess(base) && base != "env" {
		return harnessInRuntimeArgs(base, rest)
	}
	return harnessFromPathOrPkg(cmd)
}

func runtimeFlagTakesValue(flag string) bool {
	switch flag {
	case "-r", "--require", "--import", "--loader", "--experimental-loader",
		"-C", "--conditions", "--env-file", "--env-file-if-exists",
		"--diagnostic-dir", "--redirect-warnings", "--heapsnapshot-near-heap-limit",
		"--title", "--config", "--tsconfig":
		return true
	}
	return false
}

func harnessFromPathOrPkg(arg string) (core.Kind, bool) {
	if arg == "" {
		return "", false
	}
	slash := filepath.ToSlash(arg)
	base := filepath.Base(slash)
	for _, ext := range []string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts"} {
		base = strings.TrimSuffix(base, ext)
	}
	if slices.Contains(core.Kinds(), core.Kind(base)) {
		return core.Kind(base), true
	}
	// A harness package counts as a whole package spec (`npx
	// @openai/codex@0.200.0`) or, in a script path, only with one of its
	// entrypoints right below it: a checkout named pi-coding-agent-tools, or
	// a helper script that sits in a pi-coding-agent directory, is no harness.
	var parts []string
	for _, c := range strings.Split(strings.ToLower(slash), "/") {
		if i := strings.LastIndex(c, "@"); i > 0 {
			c = c[:i]
		}
		parts = append(parts, c)
	}
	script := slices.Contains([]string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts"}, filepath.Ext(slash)) || strings.HasPrefix(slash, "/") || strings.HasPrefix(slash, ".")
	for _, h := range harnessPackages {
		n := len(h.name)
		if !script {
			if len(parts) >= n && slices.Equal(parts[len(parts)-n:], h.name) &&
				(len(parts) == n || len(parts) == n+1 && strings.HasPrefix(parts[0], "@")) {
				return h.kind, true
			}
			continue
		}
		for i := 0; i+n <= len(parts); i++ {
			if !slices.Equal(parts[i:i+n], h.name) {
				continue
			}
			entry := strings.Join(parts[i+n:], "/")
			entry = strings.TrimSuffix(entry, filepath.Ext(entry))
			if slices.Contains([]string{"cli", "dist/cli", "dist/bundle/cli", "bin/cli", "bin/" + string(h.kind)}, entry) {
				return h.kind, true
			}
		}
	}
	return "", false
}

// harnessPackages are the npm packages a runtime hosts a harness from, as
// path components (scope included where the bare name is too generic).
var harnessPackages = []struct {
	kind core.Kind
	name []string
}{
	{core.Claude, []string{"claude-code"}},
	{core.Codex, []string{"@openai", "codex"}},
	{core.Pi, []string{"pi-coding-agent"}},
	{core.Pi, []string{"1st-pi"}},
	{core.Agy, []string{"antigravity-cli"}},
}

// harnessAncestor is the nearest process above this one that is an agent
// harness; ok is false when none is.
func harnessAncestor(ancestors []proc) (proc, core.Kind, bool) {
	for i, p := range ancestors {
		if i > 0 {
			if k, ok := harnessKind(p); ok {
				return p, k, true
			}
		}
	}
	return proc{}, "", false
}
