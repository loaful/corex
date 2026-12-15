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
		return writeErrorsTable(w, errs)
	}
}

func writeErrorsTable(w io.Writer, errs []fault.Info) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "CODE\tEXIT\tRETRYABLE\tDESCRIPTION")
	for _, e := range errs {
		retry := "no"
		if e.Retryable {
			retry = "yes"
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", out.Visible(string(e.Code)), e.Exit, retry, out.Visible(e.Description))
	}
	return tw.Flush()
}

func schemaText(s cli.Schema) func(io.Writer) error {
	return func(w io.Writer) error {
		fmt.Fprintln(w, "Envelope:")
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintf(tw, "  version:\t%d\n", s.Envelope.Version)
		fmt.Fprintf(tw, "  modes:\t%s\n", out.Visible(s.Envelope.Modes))
		fmt.Fprintf(tw, "  streams:\t%s\n", out.Visible(s.Envelope.Streams))
		fmt.Fprintf(tw, "  partial:\t%s\n", out.Visible(s.Envelope.Partial))
		fmt.Fprintf(tw, "  trace_env:\t%s\n", out.Visible(s.Envelope.TraceEnv))
		if err := tw.Flush(); err != nil {
			return err
		}

		fmt.Fprintln(w, "\nGroups:")
		gtw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(gtw, "  GROUP\tSUMMARY")
		for _, g := range s.Groups {
			fmt.Fprintf(gtw, "  %s\t%s\n", out.Visible(g.Name), out.Visible(g.Summary))
		}
		if err := gtw.Flush(); err != nil {
			return err
		}

		fmt.Fprintln(w, "\nCommands:")
		ctw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(ctw, "  COMMAND\tTIER\tSUMMARY")
		for _, cmd := range s.Commands {
			fmt.Fprintf(ctw, "  %s\t%s\t%s\n", out.Visible(cmd.Name), out.Visible(string(cmd.Tier)), out.Visible(cmd.Summary))
		}
		if err := ctw.Flush(); err != nil {
			return err
		}

		fmt.Fprintln(w, "\nErrors:")
		return writeErrorsTable(w, s.Errors)
	}
}

func schemaCommandText(info cli.CommandInfo) func(io.Writer) error {
	return func(w io.Writer) error {
		fmt.Fprintf(w, "%s\n%s\n", out.Visible(info.Name), out.Visible(info.Summary))
		traits := []string{"tier=" + string(info.Tier)}
		if info.Mutating {
			traits = append(traits, "mutating")
		} else {
			traits = append(traits, "read-only")
		}
		if info.Idempotent {
			traits = append(traits, "idempotent")
		}
		if info.DryRun {
			traits = append(traits, "dry-run")
		}
		if info.Guard != "" {
			traits = append(traits, "guard="+string(info.Guard))
		}
		if info.Audience != "" {
			traits = append(traits, "audience="+string(info.Audience))
		}
		if len(info.Roles) > 0 {
			traits = append(traits, "roles="+strings.Join(info.Roles, ","))
		}
		fmt.Fprintf(w, "Traits: %s\n", out.Visible(strings.Join(traits, ", ")))

		if len(info.Args) > 0 {
			fmt.Fprintln(w, "\nArguments:")
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "  NAME\tKIND\tREQUIRED\tHELP")
			for _, a := range info.Args {
				req := "no"
				if a.Required {
					req = "yes"
				}
				fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", out.Visible(a.Name), out.Visible(string(a.Kind)), req, out.Visible(a.Help))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
		}

		if len(info.Flags) > 0 {
			fmt.Fprintln(w, "\nFlags:")
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "  FLAG\tKIND\tDEFAULT\tHELP")
			for _, f := range info.Flags {
				kind := string(f.Kind)
				if f.Kind == cli.KindEnum && len(f.Enum) > 0 {
					kind = strings.Join(f.Enum, "|")
				}
				def := f.Default
				if def == "" {
					def = "-"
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
