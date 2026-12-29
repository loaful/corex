package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
)

const (
	// projectWait bounds a command that may wait for a Coordinator to start, and
	// answers before its own bound when that takes longer.
	projectWait = 75 * time.Second
	// dismissWait is an end's, which waits for the one under way whole.
	dismissWait = 150 * time.Second
)

// projectList lists the projects of a Hub and who holds each (app.ListProjects).
func projectList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	projects, err := env.ListProjects(ctx, c.Getenv, in.Str("hub"), in.Str("project"))
	if err != nil {
		return cli.Result{}, err
	}
	page, err := cli.Page(projects, in, "project list|"+in.Str("hub")+"|"+in.Str("project"))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page, Human: projectsText(page.Items)}, nil
}

// projectAppoint gives a project a Coordinator, on the user's words
// (app.AppointProject).
func projectAppoint(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, projectWait)
	defer cancel()
	res, err := env.AppointProject(ctx, op, app.AppointRequest{Hub: in.Str("hub"), Project: in.Arg("project"), Repos: in.All("repo"),
		Harness: in.Str("harness"), Model: in.Str("model"), Effort: in.Str("effort"), Replace: in.Bool("replace"), Asked: asked, DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: appointedText(res)}, nil
}

// projectDismiss ends it (app.DismissProject).
func projectDismiss(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, dismissWait)
	defer cancel()
	res, err := env.DismissProject(ctx, op, app.DismissRequest{Hub: in.Str("hub"), Project: in.Arg("project"), Asked: asked, DryRun: in.DryRun()})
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
		_, err := fmt.Fprintf(w, "%s%s: %s; %s\n", dry, cell(r.Project.Name, 80), whole(appointmentText(*r.Appointed)), whole(coordinatorText(r.Coordinator)))
		return err
	}
}

// coordinatorText is what became of a project's Coordinator, in one line.
func coordinatorText(c app.CoordinatorView) string {
	on := strings.TrimSpace(strings.Join([]string{string(c.Harness), c.Model, c.Effort}, " "))
	switch c.Status {
	case app.CoordinatorHere:
		return string(c.Handle) + " is its Coordinator"
	case app.CoordinatorOpened:
		return "opened " + string(c.Handle) + " as its Coordinator (" + on + ")"
	case app.CoordinatorStarting:
		return "its Coordinator is being opened (" + on + ")"
	case app.CoordinatorNotOpened:
		next := ""
		if c.Next != "" {
			next = "; run: " + c.Next
		}
		return "no Coordinator was opened (" + c.Reason + "): " + c.Detail + next
	case app.CoordinatorVacant:
		return "its Coordinator is not there now"
	}
	return "the project has no Coordinator"
}

func dismissedText(r app.DismissResult) func(io.Writer) error {
	return func(w io.Writer) error {
		switch {
		case !r.Changed:
			_, err := fmt.Fprintf(w, "%s has no Coordinator\n", cell(r.Project.Name, 80))
			return err
		case r.DryRun:
			fmt.Fprint(w, "dry run: ")
		}
		fmt.Fprintf(w, "%s has no Coordinator any more; its open Epics stay the project's (%d)\n", cell(r.Project.Name, 80), len(r.Epics))
		for _, x := range r.Epics {
			fmt.Fprintf(w, "  %s  %s  %s\n", cell(x.SessionID, 64), cell(x.Name, 80), cell(x.LifecycleState, 20))
		}
		for _, t := range r.Tasks {
			to := t.To
			if to == "" {
				to = "the desktop"
			}
			what := "goes back undone to " + to
			if t.Outcome == app.TaskCarried {
				what = "goes on, and its result comes to " + to
			}
			fmt.Fprintf(w, "  #%d  %s: %s\n", t.Seq, cell(t.Subject, 80), cell(what, 120))
		}
		return nil
	}
}

// projectSend writes to a project (app.SendToProject).
func projectSend(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	body, err := cli.ReadBody(in.Str("body"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, projectWait)
	defer cancel()
	res, err := env.SendToProject(ctx, op, app.ProjectSendRequest{Hub: in.Str("hub"), Project: in.Arg("project"), Body: body, Asked: in.Str("asked"), OpID: in.Str("op-id"), Informs: in.Bool("informs"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: projectSentText(res)}, nil
}

// projectSentText says what became of a message to a project, and which folder to
// open an agent in while nobody is there.
func projectSentText(r app.ProjectSendResult) func(io.Writer) error {
	return func(w io.Writer) error {
		kept := fmt.Sprintf("hub:%d", r.Seq)
		if r.DryRun {
			kept = "dry run: the message"
		}
		if r.Project.Holder != nil {
			_, err := fmt.Fprintf(w, "%s is for the project %s, held by %s\n", kept, cell(r.Project.Name, 80), cell(string(*r.Project.Holder), 40))
			return err
		}
		if r.Coordinator.Status != app.CoordinatorNone {
			_, err := fmt.Fprintf(w, "%s waits for the project %s; %s\n", kept, cell(r.Project.Name, 80), whole(coordinatorText(r.Coordinator)))
			return err
		}
		_, err := fmt.Fprintf(w, "%s is for the project %s, where nobody is: it waits for the next agent opened in %s\n", kept, cell(r.Project.Name, 80), whole(r.Project.Folder))
		return err
	}
}

// projectsText lists projects, each with who holds it, the folder to open an agent
// in, its open Epics with what waits on them, and the messages nothing has
// answered.
func projectsText(projects []app.ProjectView) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(projects) == 0 {
			_, err := fmt.Fprintln(w, "The Hub has no project: a folder directly under its projects directory is one.")
			return err
		}
		for _, d := range projects {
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
				if m.FromProject != "" {
					from = m.FromProject + " (" + from + ")"
				}
				fmt.Fprintf(w, "  #%d  %s  message from %s: %s\n", m.Seq, when(m.At), cell(from, 80), cell(m.Subject, 80))
				if len(m.Epics) > 0 {
					fmt.Fprintf(w, "    its Epic is open: %s\n", cell(strings.Join(m.Epics, ", "), 160))
				}
			}
		}
		_, err := fmt.Fprintln(w, "\nread an entry: corex hub inbox --since <its number - 1> --limit 1")
		return err
	}
}
