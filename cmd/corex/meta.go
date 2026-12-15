package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/guide"
	"github.com/loaful/corex/internal/out"
)

// skillTopic is one topic of the agent guide as `skill list` lists it.
type skillTopic struct {
	Topic   string `json:"topic"`
	Summary string `json:"summary"`
	Bytes   int    `json:"bytes"`
}

// skillList is the guide's index: its topics, and the same index as
// markdown for --text.
func skillList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	var items []skillTopic
	for _, t := range guide.Topics() {
		items = append(items, skillTopic{Topic: t.Name, Summary: t.Summary, Bytes: t.Size})
	}
	return cli.Result{Data: cli.List[skillTopic]{Items: items, Total: len(items)}, Human: line(guide.Index("corex"))}, nil
}

// skillShow prints one topic, or without a topic the index. A topic the
// binary does not have (a stub installed by an older one names it) is
// not_found with the current topics.
func skillShow(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	name := in.Arg("topic")
	if name == "" {
		md := guide.Index("corex")
		return cli.Result{Data: map[string]any{"topic": "", "topics": guide.Names(), "markdown": md}, Markdown: md}, nil
	}
	t, ok := guide.Find(name)
	if !ok {
		names := guide.Names()
		return cli.Result{}, fault.New(fault.NotFound, "no skill topic %s; the topics are %s", name, strings.Join(names, ", ")).
			With("kind", "topic").With("topics", names).WithNext("corex skill list")
	}
	return cli.Result{Data: map[string]any{"topic": t.Name, "markdown": t.Markdown}, Markdown: t.Markdown}, nil
}

// schemaCmd describes every public command, one command, or the error
// codes. It reads nothing but the registry: no home, config, or PATH.
func schemaCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	r := registry()
	words := in.Rest("command")
	switch {
	case len(words) == 0:
		s := r.Schema()
		return cli.Result{Data: s, Human: schemaText(s)}, nil
	case len(words) == 1 && words[0] == "errors":
		errs := fault.Table()
		return cli.Result{Data: map[string]any{"errors": errs}, Human: schemaErrorsText(errs)}, nil
	}
	if cmd := r.Find(words...); cmd != nil {
		info := cmd.Info()
		return cli.Result{Data: info, Human: schemaCommandText(info)}, nil
	}
	return cli.Result{}, cli.Usage(c.Cmd, "no command %q: `corex schema` lists every command", strings.Join(words, " "))
}

func schemaErrorsText(errs []fault.Info) func(io.Writer) error {
	return func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "CODE\tEXIT\tRETRYABLE\tDESCRIPTION")
		for _, e := range errs {
			fmt.Fprintf(tw, "%s\t%d\t%t\t%s\n", out.Visible(string(e.Code)), e.Exit, e.Retryable, out.Visible(e.Description))
		}
		return tw.Flush()
	}
}

func schemaText(s cli.Schema) func(io.Writer) error {
	return func(w io.Writer) error {
		fmt.Fprintln(w, "Envelope:")
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintf(tw, "  version:\t%d\n", s.Envelope.Version)
		fmt.Fprintf(tw, "  modes:\t%s\n", out.Visible(s.Envelope.Modes))
		fmt.Fprintf(tw, "  streams:\t%s\n", out.Visible(s.Envelope.Streams))
		fmt.Fprintf(tw, "  trace_env:\t%s\n", out.Visible(s.Envelope.TraceEnv))
		fmt.Fprintf(tw, "  list:\t%s\n", out.Visible(s.Envelope.List))
		fmt.Fprintf(tw, "  partial:\t%s\n", out.Visible(s.Envelope.Partial))
		if err := tw.Flush(); err != nil {
			return err
		}

		fmt.Fprintln(w, "\nGroups:")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  GROUP\tSUMMARY")
		for _, g := range s.Groups {
			fmt.Fprintf(tw, "  %s\t%s\n", out.Visible(g.Name), out.Visible(g.Summary))
		}
		if err := tw.Flush(); err != nil {
			return err
		}

		fmt.Fprintln(w, "\nCommands:")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  COMMAND\tTIER\tGUARD\tSUMMARY")
		for _, cmd := range s.Commands {
			guard := "-"
			if cmd.Guard != "" {
				guard = string(cmd.Guard)
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", out.Visible(cmd.Name), out.Visible(string(cmd.Tier)), out.Visible(guard), out.Visible(cmd.Summary))
		}
		if err := tw.Flush(); err != nil {
			return err
		}

		fmt.Fprintln(w, "\nErrors:")
		return schemaErrorsText(s.Errors)(w)
	}
}

func schemaCommandText(info cli.CommandInfo) func(io.Writer) error {
	return func(w io.Writer) error {
		fmt.Fprintf(w, "corex %s\n\n%s\n", out.Visible(info.Name), out.Visible(info.Summary))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw)
		fmt.Fprintf(tw, "tier:\t%s\n", out.Visible(string(info.Tier)))
		fmt.Fprintf(tw, "mutating:\t%t\n", info.Mutating)
		fmt.Fprintf(tw, "idempotent:\t%t\n", info.Idempotent)
		fmt.Fprintf(tw, "dry_run:\t%t\n", info.DryRun)
		fmt.Fprintf(tw, "audience:\t%s\n", out.Visible(string(info.Audience)))
		if info.Guard != "" {
			fmt.Fprintf(tw, "guard:\t%s\n", out.Visible(string(info.Guard)))
		}
		if len(info.Roles) > 0 {
			fmt.Fprintf(tw, "roles:\t%s\n", out.Visible(strings.Join(info.Roles, ", ")))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if len(info.Args) > 0 {
			fmt.Fprintln(w, "\nArguments:")
			tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "  ARG\tKIND\tREQUIRED\tHELP")
			for _, a := range info.Args {
				name := "<" + a.Name + ">"
				if a.Rest {
					name = "<" + a.Name + "...>"
				}
				fmt.Fprintf(tw, "  %s\t%s\t%t\t%s\n", out.Visible(name), out.Visible(string(a.Kind)), a.Required, out.Visible(a.Help))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
		}
		if len(info.Flags) > 0 {
			fmt.Fprintln(w, "\nFlags:")
			tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "  FLAG\tKIND\tDEFAULT\tHELP")
			for _, f := range info.Flags {
				kind := string(f.Kind)
				if f.Kind == cli.KindEnum && len(f.Enum) > 0 {
					kind = strings.Join(f.Enum, "|")
				}
				def := "-"
				if f.Default != "" {
					def = f.Default
				}
				fmt.Fprintf(tw, "  --%s\t%s\t%s\t%s\n", out.Visible(f.Name), out.Visible(kind), out.Visible(def), out.Visible(f.Help))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
		}
		if len(info.Guardrails) > 0 {
			fmt.Fprintln(w, "\nGuardrails:")
			for _, g := range info.Guardrails {
				fmt.Fprintf(w, "  - %s\n", out.Visible(g))
			}
		}
		if info.Result != "" {
			fmt.Fprintf(w, "\nResult: %s\n", out.Visible(info.Result))
		}
		if len(info.Examples) > 0 {
			fmt.Fprintln(w, "\nExamples:")
			for _, ex := range info.Examples {
				fmt.Fprintf(w, "  %s\n", out.Visible(ex))
			}
		}
		return nil
	}
}

func versionCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	v := version()
	return cli.Result{Data: map[string]any{"version": v}, Human: line(v)}, nil
}
