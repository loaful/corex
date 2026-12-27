package main

import (
	"fmt"
	"io"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
)

// deskList lists the desks of a Hub and who holds each (app.ListDesks).
func deskList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	desks, err := env.ListDesks(ctx, c.Getenv, in.Str("hub"), in.Str("desk"))
	if err != nil {
		return cli.Result{}, err
	}
	page, err := cli.Page(desks, in, "desk list|"+in.Str("hub")+"|"+in.Str("desk"))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page, Human: desksText(page.Items)}, nil
}

// desksText lists desks, each with who holds it, the folder to open an agent
// in, and its open Epics with what waits on them.
func desksText(desks []app.DeskView) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(desks) == 0 {
			_, err := fmt.Fprintln(w, "The Hub has no desk: a folder directly under its projects directory is one.")
			return err
		}
		for _, d := range desks {
			holder := "nobody"
			if d.Holder != nil {
				holder = string(*d.Holder)
			}
			gone := ""
			if d.Missing {
				gone = " (the folder is gone)"
			}
			fmt.Fprintf(w, "%s  held by %s  %s%s\n", cell(d.Name, 80), cell(holder, 40), whole(d.Folder), gone)
			for _, x := range d.Epics {
				fmt.Fprintf(w, "  %s  %s  %s\n", cell(x.SessionID, 64), cell(x.Name, 80), cell(x.LifecycleState, 20))
				for _, wait := range x.Waits {
					fmt.Fprintf(w, "    #%d  %s  %s %s\n", wait.Seq, when(wait.At), cell(wait.Kind, 20), cell(wait.Subject, 80))
				}
			}
		}
		_, err := fmt.Fprintln(w, "\nread an entry: corex hub inbox --since <its number - 1> --limit 1")
		return err
	}
}
