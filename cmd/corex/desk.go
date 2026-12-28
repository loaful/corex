package main

import (
	"fmt"
	"io"
	"strings"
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

// deskAppoint gives a project a Coordinator, on the user's words
// (app.AppointDesk).
func deskAppoint(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.AppointDesk(ctx, op, app.AppointRequest{Hub: in.Str("hub"), Desk: in.Arg("desk"), Repos: in.All("repo"),
		Harness: in.Str("harness"), Model: in.Str("model"), Effort: in.Str("effort"), Asked: asked, DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: appointedText(res)}, nil
}

// deskDismiss ends it (app.DismissDesk).
func deskDismiss(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.DismissDesk(ctx, op, app.DismissRequest{Hub: in.Str("hub"), Desk: in.Arg("desk"), Asked: asked, DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: dismissedText(res)}, nil
}

// appointmentText is a standing appointment in one line.
func appointmentText(a app.AppointmentView) string {
	repos := "no repository"
	if len(a.Repos) > 0 {
		repos = strings.Join(a.Repos, ", ")
	}
	on := ""
	if a.Harness != "" {
		on = "; opened on " + strings.TrimSpace(strings.Join([]string{string(a.Harness), a.Model, a.Effort}, " "))
	}
	return "Coordinator appointed " + when(a.Since) + " by " + string(a.By) + "; " + repos + on
}

func appointedText(r app.AppointResult) func(io.Writer) error {
	return func(w io.Writer) error {
		dry := ""
		if r.DryRun {
			dry = "dry run: "
		}
		who := "nobody is there"
		if r.Desk.Holder != nil {
			who = string(*r.Desk.Holder) + " is it"
		}
		_, err := fmt.Fprintf(w, "%s%s: %s; %s\n", dry, cell(r.Desk.Name, 80), whole(appointmentText(*r.Appointed)), cell(who, 60))
		return err
	}
}

func dismissedText(r app.DismissResult) func(io.Writer) error {
	return func(w io.Writer) error {
		switch {
		case !r.Changed:
			_, err := fmt.Fprintf(w, "%s has no Coordinator\n", cell(r.Desk.Name, 80))
			return err
		case r.DryRun:
			fmt.Fprint(w, "dry run: ")
		}
		fmt.Fprintf(w, "%s has no Coordinator any more; its open Epics stay the desk's (%d)\n", cell(r.Desk.Name, 80), len(r.Epics))
		for _, x := range r.Epics {
			fmt.Fprintf(w, "  %s  %s  %s\n", cell(x.SessionID, 64), cell(x.Name, 80), cell(x.LifecycleState, 20))
		}
		return nil
	}
}

// deskSend writes to a desk (app.SendToDesk).
func deskSend(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	body, err := cli.ReadBody(in.Str("body"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.SendToDesk(ctx, op, app.DeskSendRequest{Hub: in.Str("hub"), Desk: in.Arg("desk"), Body: body, Asked: in.Str("asked"), OpID: in.Str("op-id"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: deskSentText(res)}, nil
}

// deskSentText says what became of a message to a desk, and which folder to
// open an agent in while nobody is there.
func deskSentText(r app.DeskSendResult) func(io.Writer) error {
	return func(w io.Writer) error {
		kept := fmt.Sprintf("hub:%d", r.Seq)
		if r.DryRun {
			kept = "dry run: the message"
		}
		if r.Desk.Holder != nil {
			_, err := fmt.Fprintf(w, "%s is for the desk %s, held by %s\n", kept, cell(r.Desk.Name, 80), cell(string(*r.Desk.Holder), 40))
			return err
		}
		_, err := fmt.Fprintf(w, "%s is for the desk %s, where nobody is: it waits for the next agent opened in %s\n", kept, cell(r.Desk.Name, 80), whole(r.Desk.Folder))
		return err
	}
}

// desksText lists desks, each with who holds it, the folder to open an agent
// in, its open Epics with what waits on them, and the messages nothing has
// answered.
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
			if d.Appointed != nil {
				fmt.Fprintf(w, "  %s\n", whole(appointmentText(*d.Appointed)))
			}
			for _, x := range d.Epics {
				fmt.Fprintf(w, "  %s  %s  %s\n", cell(x.SessionID, 64), cell(x.Name, 80), cell(x.LifecycleState, 20))
				for _, wait := range x.Waits {
					fmt.Fprintf(w, "    #%d  %s  %s %s\n", wait.Seq, when(wait.At), cell(wait.Kind, 20), cell(wait.Subject, 80))
				}
			}
			for _, m := range d.Messages {
				from := string(m.By)
				if m.FromDesk != "" {
					from = m.FromDesk + " (" + from + ")"
				}
				fmt.Fprintf(w, "  #%d  %s  message from %s: %s\n", m.Seq, when(m.At), cell(from, 80), cell(m.Subject, 80))
			}
		}
		_, err := fmt.Fprintln(w, "\nread an entry: corex hub inbox --since <its number - 1> --limit 1")
		return err
	}
}
