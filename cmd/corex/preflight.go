package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/rex"
)

const preflightTimeout = 2 * time.Second

// preflightCheck is one read-only runtime prerequisite probe reported by
// `corex install setup` and `corex install status`.
type preflightCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // ok | warn | fail
	Summary string `json:"summary"`
	Fix     string `json:"fix,omitempty"`
}

// preflightProbes holds the side-effect-free system probes run by runPreflight.
// Tests replace individual fields to simulate missing/old binaries or daemons.
type preflightProbes struct {
	resolveRex       func() (string, error)
	checkRexServer   func(ctx context.Context, rexBin string) error
	resolveAMQ       func() (string, error)
	checkAMQVersion  func(ctx context.Context, amqBin string) (string, error)
	codexDaemonState func(ctx context.Context) (running bool, detail string, err error)
}

func defaultPreflightProbes() preflightProbes {
	return preflightProbes{
		resolveRex: rex.ResolveBin,
		checkRexServer: func(ctx context.Context, rexBin string) error {
			_, err := rex.Client{Bin: rexBin}.Whoami(ctx)
			return err
		},
		resolveAMQ:       amq.ResolveBin,
		checkAMQVersion:  amq.CheckVersion,
		codexDaemonState: detectCodexDaemon,
	}
}

func runPreflight(ctx context.Context, agents []install.Agent, hooks []codexHooks, probes preflightProbes) []preflightCheck {
	checks := []preflightCheck{
		probeRex(ctx, probes),
		probeAMQ(ctx, probes),
	}
	if hasAgentKind(agents, core.Codex) {
		checks = append(checks, probeCodexHooks(hooks), probeCodexDaemon(ctx, probes))
	}
	return checks
}

func hasAgentKind(agents []install.Agent, kind core.Kind) bool {
	for _, a := range agents {
		if a.Kind == kind {
			return true
		}
	}
	return false
}

func probeRex(ctx context.Context, probes preflightProbes) preflightCheck {
	bin, err := probes.resolveRex()
	if err != nil {
		return preflightCheck{
			Name:    "rex",
			Status:  "fail",
			Summary: "rex binary not found",
			Fix:     "install Rex (https://www.superlogical.com/rex/docs) or set COREX_REX",
		}
	}
	if probes.checkRexServer == nil {
		return preflightCheck{Name: "rex", Status: "ok", Summary: bin}
	}
	pctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	err = probes.checkRexServer(pctx, bin)
	switch {
	case err == nil:
		return preflightCheck{Name: "rex", Status: "ok", Summary: bin + " (server reachable)"}
	case errors.Is(err, rex.ErrUnreachable):
		return preflightCheck{
			Name:    "rex",
			Status:  "warn",
			Summary: bin + " (Rex server not reachable)",
			Fix:     "open Rex and start agent sessions inside a Rex terminal",
		}
	case errors.Is(err, rex.ErrNoBinary):
		return preflightCheck{
			Name:    "rex",
			Status:  "fail",
			Summary: fmt.Sprintf("rex binary at %s cannot be executed", bin),
			Fix:     "install Rex (https://www.superlogical.com/rex/docs) or set COREX_REX",
		}
	default:
		return preflightCheck{
			Name:    "rex",
			Status:  "warn",
			Summary: fmt.Sprintf("%s (server probe failed: %v)", bin, err),
			Fix:     "open Rex and start agent sessions inside a Rex terminal",
		}
	}
}

func probeAMQ(ctx context.Context, probes preflightProbes) preflightCheck {
	bin, err := probes.resolveAMQ()
	if err != nil {
		return preflightCheck{
			Name:    "amq",
			Status:  "fail",
			Summary: fmt.Sprintf("amq binary not found (requires amq >= %s)", amq.MinVersion),
			Fix:     "brew install est7/tap/corex (or install amq >= 0.172.0 and ensure it is on PATH, or set COREX_AMQ)",
		}
	}
	pctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	ver, err := probes.checkAMQVersion(pctx, bin)
	switch {
	case err == nil:
		summary := bin
		if ver != "" {
			summary = fmt.Sprintf("%s (%s >= %s)", bin, ver, amq.MinVersion)
		}
		return preflightCheck{Name: "amq", Status: "ok", Summary: summary}
	case errors.Is(err, amq.ErrAmqTooOld):
		summary := fmt.Sprintf("%s is too old (requires amq >= %s)", bin, amq.MinVersion)
		if ver != "" {
			summary = fmt.Sprintf("%s (%s) is too old (requires amq >= %s)", bin, ver, amq.MinVersion)
		}
		return preflightCheck{
			Name:    "amq",
			Status:  "fail",
			Summary: summary,
			Fix:     "brew update && brew upgrade amq",
		}
	default:
		return preflightCheck{
			Name:    "amq",
			Status:  "warn",
			Summary: fmt.Sprintf("%s (could not verify version >= %s: %v)", bin, amq.MinVersion, err),
			Fix:     "run `amq --version` and ensure amq >= 0.172.0 (`brew update && brew upgrade amq`)",
		}
	}
}

func probeCodexHooks(hooks []codexHooks) preflightCheck {
	var unapproved []string
	for _, h := range hooks {
		for _, u := range h.Unapproved {
			unapproved = append(unapproved, formatCodexHookReview(u))
		}
	}
	if len(unapproved) == 0 {
		return preflightCheck{
			Name:    "codex-hooks",
			Status:  "ok",
			Summary: "all installed Codex hooks are approved",
		}
	}
	return preflightCheck{
		Name:    "codex-hooks",
		Status:  "fail",
		Summary: fmt.Sprintf("%d Codex hook(s) awaiting approval: %s", len(unapproved), strings.Join(unapproved, ", ")),
		Fix:     "open a Codex session and run /hooks to approve them",
	}
}

func probeCodexDaemon(ctx context.Context, probes preflightProbes) preflightCheck {
	pctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	running, detail, err := probes.codexDaemonState(pctx)
	if err != nil {
		return preflightCheck{
			Name:    "codex-daemon",
			Status:  "warn",
			Summary: fmt.Sprintf("could not check Codex shared daemon status: %v", err),
			Fix:     "if a shared Codex daemon is running, run `codex app-server daemon stop` and launch Codex with `codex --no-daemon`",
		}
	}
	if running {
		summary := "Codex shared daemon is running"
		if detail != "" {
			summary = fmt.Sprintf("Codex shared daemon is running (%s)", detail)
		}
		return preflightCheck{
			Name:    "codex-daemon",
			Status:  "fail",
			Summary: summary,
			Fix:     "codex app-server daemon stop && launch Codex with `codex --no-daemon`",
		}
	}
	return preflightCheck{
		Name:    "codex-daemon",
		Status:  "ok",
		Summary: "no active Codex shared daemon detected",
	}
}

// detectCodexDaemon checks (read-only, never stopping it) whether a Codex
// shared app-server daemon is currently running.
func detectCodexDaemon(ctx context.Context) (bool, string, error) {
	if codexBin, err := exec.LookPath("codex"); err == nil {
		cmd := exec.CommandContext(ctx, codexBin, "app-server", "daemon", "status")
		cmd.WaitDelay = 500 * time.Millisecond
		var buf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &buf, &buf
		err := cmd.Run()
		out := strings.TrimSpace(buf.String())
		if running, known := parseCodexDaemonStatus(out, err); known {
			if running {
				return true, firstLine(out), nil
			}
			return false, "", nil
		}
	}
	return detectCodexDaemonProcess(ctx)
}

func parseCodexDaemonStatus(out string, err error) (running bool, known bool) {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "not running"), strings.Contains(low, "stopped"), strings.Contains(low, "inactive"), strings.Contains(low, "no daemon"):
		return false, true
	case err == nil && (strings.Contains(low, "running") || strings.Contains(low, "pid")):
		return true, true
	default:
		return false, false
	}
}

func detectCodexDaemonProcess(ctx context.Context) (bool, string, error) {
	cmd := exec.CommandContext(ctx, "ps", "-eo", "pid=,args=")
	cmd.WaitDelay = 500 * time.Millisecond
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return false, "", err
	}
	return matchCodexDaemonPS(out.String(), os.Getpid())
}

func matchCodexDaemonPS(psOutput string, selfPID int) (bool, string, error) {
	for _, line := range strings.Split(psOutput, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == selfPID {
			continue
		}
		args := fields[1:]
		if isCodexDaemonCommand(args) {
			return true, fmt.Sprintf("pid %d", pid), nil
		}
	}
	return false, "", nil
}

func isCodexDaemonCommand(args []string) bool {
	hasCodex := false
	hasAppServer := false
	hasDaemon := false
	for _, a := range args {
		low := strings.ToLower(a)
		base := low
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		if base == "codex" || strings.HasPrefix(base, "codex-") {
			hasCodex = true
		}
		if low == "app-server" {
			hasAppServer = true
		}
		if low == "daemon" {
			hasDaemon = true
		}
		if low == "status" || low == "stop" || low == "help" || low == "--help" {
			return false
		}
	}
	return hasCodex && hasAppServer && hasDaemon
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}
