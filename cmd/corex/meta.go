package main

import (
	"io"
	"strings"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/guide"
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
		if now, ok := guide.Find(renamed[name]); ok {
			next := "corex skill show " + now.Name + " --text"
			return cli.Result{}, fault.New(fault.NotFound, "the skill topic %s is now %s", name, now.Name).With("kind", "topic").WithHint("run `" + next + "`").WithNext(next)
		}
		names := guide.Names()
		return cli.Result{}, fault.New(fault.NotFound, "no skill topic %s; the topics are %s", name, strings.Join(names, ", ")).
			With("kind", "topic").With("topics", names).WithNext("corex skill list")
	}
	return cli.Result{Data: map[string]any{"topic": t.Name, "markdown": t.Markdown}, Markdown: t.Markdown}, nil
}

// schemaCmd describes the public commands: what there is, one group, one
// command, all of them, or the error codes. It reads nothing but the registry: no home, config, or PATH.
func schemaCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	r := registry()
	words := in.Rest("command")
	switch {
	case in.Bool("all") && len(words) > 0:
		return cli.Result{}, cli.Usage(c.Cmd, "--all describes every command, and takes no name")
	case in.Bool("all"):
		return cli.Result{Data: r.Schema()}, nil
	case len(words) == 0:
		return cli.Result{Data: r.SchemaIndex()}, nil
	case len(words) == 1 && words[0] == "errors":
		return cli.Result{Data: map[string]any{"errors": fault.Table()}}, nil
	}
	if cmd := r.Find(words...); cmd != nil {
		return cli.Result{Data: cmd.Info()}, nil
	}
	if g, ok := r.SchemaGroup(words); ok {
		return cli.Result{Data: g}, nil
	}
	return cli.Result{}, cli.Usage(c.Cmd, "no command %q: `corex schema` lists every group and its verbs", strings.Join(words, " "))
}

func versionCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	v := version()
	return cli.Result{Data: map[string]any{"version": v}, Human: line(v)}, nil
}

// helpCmd is `corex help [words...]`: the help page `corex <words> --help`
// prints, and for words that name nothing a usage error with what they may
// have meant.
func helpCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	h, err := registry().HelpFor(in.Rest("command"))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: h, Human: func(w io.Writer) error {
		_, err := io.WriteString(w, h.Text)
		return err
	}}, nil
}

// completionCmd prints the shell's completion script, built from the
// registry, in every mode: it is a script for the shell, never an envelope.
func completionCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	script, err := registry().Completion(in.Arg("shell"))
	if err != nil {
		return cli.Result{}, cli.Usage(c.Cmd, "%v", err)
	}
	if _, err := io.WriteString(c.Out.Frames(), script); err != nil {
		return cli.Result{Streamed: true}, err
	}
	return cli.Result{Streamed: true}, nil
}
