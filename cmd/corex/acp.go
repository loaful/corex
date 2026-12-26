package main

import (
	"log/slog"

	"github.com/loaful/corex/internal/acp"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// acpServe serves an ACP client on stdin and stdout, which carries nothing
// but the protocol: whatever goes wrong is an answer there, or a line on
// stderr. Who started it is decided once, before the first message: a parent
// that exits later must not make an Epic's agent look like the user.
func acpServe(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	skip := in.Bool("dangerously-skip-permissions")
	op, refused := app.ClientOperator(c.Getenv, skip)
	paths, err := store.DefaultPaths()
	if err != nil {
		return cli.Result{}, err
	}
	stderr := c.Out.Stderr
	defer divertDiagnostics(stderr)()
	c.Warn.Discard()
	err = acp.Serve(c, acp.Config{
		In: c.Stdin, Out: c.Out.Frames(), Version: version(), Store: store.Store{P: paths},
		Operator: op, Refused: refused, SkipPermissions: skip,
		OnRefused: func() {
			if f, ok := fault.As(refused); ok {
				app.RecordGuardDenied(c, c.Cmd.Name(), false, c.Getenv, f)
			}
		},
		Env: func() (app.Env, error) { return app.NewEnv(c.Getenv("REX_SERVER")) },
		Log: slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	return cli.Result{Streamed: true}, err
}
