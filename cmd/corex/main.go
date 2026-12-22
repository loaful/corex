// Command corex lets coding agents in Rex terminals message each
// other over AMQ. See docs/design.md.
//
// Every public command is declared once in the registry (commands.go) and
// prints one v:2 envelope through internal/out. Four internal callbacks
// stay outside it, byte for byte as installed hooks and amq wake call them:
// hook, inject, __internal watch, and __internal pane-title.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

func main() {
	os.Exit(run(os.Args[1:], out.OS(), os.Getenv, os.Stdin))
}

// run runs one invocation and returns its exit status. A panic in a public
// command is caught here: it answers with an internal error (exit 1) and a
// redacted crash dump under <state>/logs. The hook callback catches its own
// (runHook), because a harness waits for a reply on every exit.
func run(args []string, s out.Streams, getenv func(string) string, stdin io.Reader) int {
	if len(args) > 0 {
		switch args[0] {
		case "hook":
			return runHook(args[1:], s, getenv, stdin)
		case "inject":
			return runInject(args[1:], s)
		case "__internal":
			return runInternal(args[1:], s, getenv, stdin)
		}
	}
	p := registry().Printer(args, s, getenv)
	c := &cli.Ctx{Getenv: getenv, Stdin: stdin, Out: p}
	return protect(c, func() int { return execute(c, args) })
}

// protect runs f and turns a panic in it into the invocation's answer: an
// internal error (exit 1) in the output mode the caller asked for, naming
// a redacted crash dump under <state>/logs.
func protect(c *cli.Ctx, f func() int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			p := c.Out
			if c.Cmd != nil {
				p.Verb = c.Cmd.Name()
			}
			path := writeCrash(p.Verb, p.TraceID, r, debug.Stack())
			// The panic value may quote a secret it was handed, as the dump
			// does: the message is redacted the same way.
			code = p.Fail(fault.New(fault.Internal, "corex crashed: %s", out.Redact(fmt.Sprint(r))).With("crash_dump", path))
		}
	}()
	return f()
}

// execute runs a public command with signal handling: SIGINT or SIGTERM
// cancels its context with the signal's error (signalError), and once the
// command has cleaned up the registry answers with it: interrupted (130)
// or terminated (143).
func execute(c *cli.Ctx, args []string) int {
	p := c.Out
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case s := <-sig:
			cancel(signalError(s))
		case <-done:
		}
	}()
	c.Context = ctx
	c.Warn = out.NewWarnings(p)
	restore := divertDiagnostics(c.Warn)
	defer restore()
	return registry().Execute(c, args)
}

// signalError is the closed map's error for a signal: terminated for
// SIGTERM, interrupted for SIGINT.
func signalError(sig os.Signal) *fault.Error {
	if sig == syscall.SIGTERM {
		return fault.New(fault.Terminated, "terminated by SIGTERM, after cleanup")
	}
	return fault.New(fault.Interrupted, "interrupted by SIGINT, after cleanup")
}

// divertDiagnostics sends the app's housekeeping lines to the run's
// warnings, so a machine caller's stderr stays empty.
func divertDiagnostics(w io.Writer) func() {
	before := app.Diagnostics
	app.Diagnostics = w
	return func() { app.Diagnostics = before }
}

// writeCrash writes a redacted crash dump under <state>/logs and returns
// its path, "" when it could not be written.
func writeCrash(verb, trace string, r any, stack []byte) string {
	paths, err := store.DefaultPaths()
	if err != nil {
		return ""
	}
	if err := os.MkdirAll(paths.Logs(), 0o700); err != nil {
		return ""
	}
	now := time.Now().UTC()
	path := filepath.Join(paths.Logs(), "crash-"+now.Format("20060102T150405.000000000Z")+".txt")
	body := fmt.Sprintf("time: %s\nversion: %s\nverb: %s\ntrace_id: %s\npanic: %v\n\n%s", now.Format(time.RFC3339Nano), version(), verb, trace, r, stack)
	if err := os.WriteFile(path, []byte(out.Redact(body)), 0o600); err != nil {
		return ""
	}
	return path
}

// buildVersion is set at release builds: -ldflags "-X main.buildVersion=v0.1.0".
var buildVersion string

func version() string {
	if buildVersion != "" {
		return buildVersion
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	rev, dirty := "", false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "devel"
	}
	if dirty {
		rev += "-modified"
	}
	return rev
}

// caller resolves the Rex location of the agent running a command (see
// app.Env.Caller) and an Env that talks to its server.
func caller(c *cli.Ctx) (app.Env, app.Location, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return app.Env{}, app.Location{}, err
	}
	env.Progress = c.Out.ProgressReporter()
	ctx, cancel := context.WithTimeout(c, 10*time.Second)
	defer cancel()
	loc, err := env.Caller(ctx, c.Getenv)
	if err != nil {
		return app.Env{}, app.Location{}, err
	}
	if loc.Server != "" && loc.Server != c.Getenv("REX_SERVER") {
		env.Rex = env.RexOn(loc.Server)
	}
	return env, loc, nil
}

// operator is the Operator running c (app.Env.ResolveOperator) with an Env
// on the default Rex server. A caller that is none gets the guard's
// refusal.
func operator(c *cli.Ctx) (app.Env, app.Operator, error) {
	return resolved(c, app.Env.ResolveOperator)
}

// reader is the Reader running c (app.Env.ResolveReader), as operator is
// for a command that writes. The refusal matches app.ErrRefused: a caller
// the registry admitted anyway is an Epic's own agent
// (cli.GuardReaderOrSelf, cli.GuardReaderOrMember).
func reader(c *cli.Ctx) (app.Env, app.Reader, error) {
	return resolved(c, app.Env.ResolveReader)
}

func resolved[P any](c *cli.Ctx, resolve func(app.Env, func(string) string) (P, error)) (app.Env, P, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		var none P
		return app.Env{}, none, err
	}
	env.Progress = c.Out.ProgressReporter()
	p, err := resolve(env, c.Getenv)
	return env, p, err
}

// onServer is env pointed at server, the Rex server its caller's agent runs
// on, when that is not REX_SERVER's.
func onServer(env app.Env, c *cli.Ctx, server string) app.Env {
	if server != "" && server != c.Getenv("REX_SERVER") {
		env.Rex = env.RexOn(server)
	}
	return env
}

// within is c's context bounded by d.
func within(c *cli.Ctx, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(c, d)
}
