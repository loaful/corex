package main

import (
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
)

// resolveRef is the registry's Resolve: the full id a session or block
// reference names (an Epic's or a consult's name, a unique id prefix),
// app.ResolveRef over the records and Rex's sessions.
func resolveRef(c *cli.Ctx, kind cli.Kind, ref string) (string, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return "", err
	}
	k := app.RefSession
	if kind == cli.KindBlockID {
		k = app.RefBlock
	}
	prefix, ok := cli.UUIDPrefix(kind, ref)
	if !ok {
		prefix = ""
	}
	ctx, cancel := within(c, 10*time.Second)
	defer cancel()
	return env.ResolveRef(ctx, k, ref, prefix)
}
