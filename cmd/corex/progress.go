package main

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// progressResult is epic progress's answer.
type progressResult struct {
	SessionID string              `json:"session_id"`
	AsOf      app.ViewCursor      `json:"as_of"`
	Narrative *app.ViewNarrative  `json:"narrative,omitempty"`
	Progress  *store.EpicProgress `json:"progress"`
	Label     string              `json:"label,omitempty"`
	DryRun    bool                `json:"dry_run,omitempty"`
}

// epicProgress records what the lead says of its Slices and of the whole. It
// is validated before any lookup of the caller or disk I/O.
func epicProgress(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	change, err := progressChange(in)
	if err != nil {
		return cli.Result{}, err
	}
	if in.Bool("clear") && !change.IsZero() {
		return cli.Result{}, cli.Usage(c.Cmd, "--clear forgets the recorded Slices: it goes with no Slice")
	}
	summary, err := readText(in.Str("summary"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	res, err := env.RecordProgress(ctx, loc, app.ProgressReport{Summary: strings.TrimSpace(summary), Change: change, Clear: in.Bool("clear"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: progressResult{SessionID: res.Session.SessionID, AsOf: res.AsOf, Narrative: res.Narrative, Progress: res.Progress, Label: res.Label, DryRun: res.DryRun},
		Warnings: untitledWarning(res.Untitled)}, nil
}

func untitledWarning(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	return []string{"no title for " + strings.Join(ids, ", ") + ": the user sees the id; ID=STAGE:TITLE gives it one"}
}

// progressChange is what the arguments and flags of epic progress say.
func progressChange(in cli.Input) (c store.ProgressChange, err error) {
	bad := func(field string, err error) error {
		return fault.New(fault.InvalidInput, "%v", err).With("field", field).WithHint("run `corex epic progress --help`")
	}
	for _, p := range []struct {
		field  string
		values []string
		add    func(string) error
	}{{"<slice>", in.Args["slice"], c.AddStage}, {"--branch", in.All("branch"), c.AddBranch}, {"--note", in.All("note"), c.AddNote}} {
		for _, v := range p.values {
			if err := p.add(v); err != nil {
				return c, bad(p.field, err)
			}
		}
	}
	c.Drop = in.All("drop")
	if in.Has("goal-id") {
		id := in.Str("goal-id")
		c.GoalID = &id
	}
	if in.Has("plan") {
		complete := in.Str("plan") == "complete"
		c.PlanComplete = &complete
	}
	return c, nil
}

// progressFlag is the flag by which a lead reports a stage with the message or
// the hand-back that changes it.
func progressFlag() cli.Flag {
	return rep(f("progress", cli.KindSingleLine, "(an Epic's lead) also record a Slice's stage, S1=STAGE[:TITLE], as epic progress does; nothing is sent when it is wrong"))
}

// reporting is run with --progress beside it: the report is checked before run
// does anything, and recorded once it is done.
func reporting(run func(*cli.Ctx, cli.Input) (cli.Result, error)) func(*cli.Ctx, cli.Input) (cli.Result, error) {
	return func(c *cli.Ctx, in cli.Input) (cli.Result, error) {
		said := in.All("progress")
		if len(said) == 0 {
			return run(c, in)
		}
		var change store.ProgressChange
		for _, v := range said {
			if err := change.AddStage(v); err != nil {
				return cli.Result{}, fault.New(fault.InvalidInput, "--progress %v", err).With("field", "--progress")
			}
		}
		env, loc, err := caller(c)
		if err != nil {
			return cli.Result{}, err
		}
		if err := env.CheckProgress(loc, change); err != nil {
			return cli.Result{}, err
		}
		res, err := run(c, in)
		if err != nil || in.DryRun() {
			return res, err
		}
		ctx, cancel := within(c, 60*time.Second)
		defer cancel()
		rec, err := env.RecordProgress(ctx, loc, app.ProgressReport{Change: change})
		if err != nil {
			next := "corex epic progress"
			for _, v := range said {
				next += " " + core.ShellWord(v)
			}
			res.Warnings = append(res.Warnings, "all but the progress is done ("+app.Classify(err).Message+"): run `"+next+"`")
			return res, nil
		}
		res.Warnings = append(res.Warnings, untitledWarning(rec.Untitled)...)
		return res, nil
	}
}

// oldRefresh writes the object epic refresh took, or its progress alone, as
// arguments of epic progress.
func oldRefresh(raw []byte) (args []string) {
	var in struct {
		Summary  string          `json:"summary"`
		Progress json.RawMessage `json:"progress"`
		Clear    bool            `json:"clear_progress"`
		store.ProgressInput
	}
	if json.Unmarshal(raw, &in) != nil {
		return nil
	}
	p := in.ProgressInput
	if len(in.Progress) > 0 {
		text := in.Progress
		var s string
		if json.Unmarshal(text, &s) == nil {
			text = json.RawMessage(s)
		}
		_ = json.Unmarshal(text, &p)
	}
	var flags []string
	for _, s := range p.Slices {
		args = append(args, s.ID+"="+string(s.Stage)+":"+s.Title)
		if s.Branch != "" {
			flags = append(flags, "--branch", s.ID+"="+s.Branch)
		}
		if s.Note != "" {
			flags = append(flags, "--note", s.ID+"="+s.Note)
		}
	}
	if p.GoalID != "" {
		flags = append(flags, "--goal-id", p.GoalID)
	}
	if len(p.Slices) > 0 && !p.PlanComplete {
		flags = append(flags, "--plan", "open")
	}
	if in.Clear {
		flags = append(flags, "--clear")
	}
	if in.Summary != "" {
		flags = append(flags, "--summary", in.Summary)
	}
	return append(args, flags...)
}
