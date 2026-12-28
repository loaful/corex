package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/blob"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// epicOpen opens an Epic for the Operator running it (app.OpenEpicFor).
// What started is in data even when part of it failed: a partial start
// exits 7 (partial_start) so the caller reads data before ok.
func epicOpen(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	goal, asked := in.Str("goal"), in.Str("asked")
	if goal == "" && asked == "" {
		return cli.Result{}, cli.Usage(c.Cmd, "an Epic needs --goal (the contract), --asked (the user's own words), or both")
	}
	goalFile, goalText, err := epicGoal(goal, c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	if asked, err = readText(asked, c.Stdin); err != nil {
		return cli.Result{}, err
	}
	task, err := app.ParseTaskRef(in.Str("for"))
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, in.Duration("timeout", 90*time.Second))
	defer cancel()
	res, err := env.OpenEpicFor(ctx, op, app.EpicRequest{Name: in.Arg("name"), Dir: in.Str("cwd"), Goal: goalFile, GoalText: goalText,
		Asked: asked, Harness: in.Str("harness"), Crew: in.Str("crew"), Hub: in.Str("hub"), Project: in.Str("project"), NoProject: in.Bool("no-project"), For: task, OpID: in.Str("op-id"), DryRun: in.DryRun()})
	return epicOpened(res, err, in.Str("op-id"), op.Personal())
}

// epicOpened is epic open's answer to what OpenEpicFor did: a session that
// started is the result even when part of the open failed (partial_start).
func epicOpened(res app.EpicResult, err error, opID string, personal bool) (cli.Result, error) {
	next := epicShowNext(res.SessionID, res.Hub, res.Linked, res.NoHub, personal)
	beside := alsoOpenWarning(res.AlsoOpen)
	switch {
	case res.SessionID == "" && err != nil:
		return cli.Result{}, err
	case err != nil:
		return cli.Result{Data: res, Warnings: beside}, partialStart("open", res.SessionID, opID, next, "the Epic's session %s started, then: %v", res.SessionID, app.Classify(err).Message).
			With("cause", app.Classify(err).Code)
	case !res.DryRun && !res.Ready():
		return cli.Result{Data: res, Warnings: beside}, partialStart("open", res.SessionID, opID, next, "the Epic's session %s started, but not every agent was adopted or linked; the user should look at its panes", res.SessionID)
	}
	return cli.Result{Data: res, Warnings: beside}, nil
}

// alsoOpenWarning tells whoever opens an Epic which others of the Hub have one
// open in the same repository, and what gives such a project one owner.
func alsoOpenWarning(others []app.EpicBeside) []string {
	if len(others) == 0 {
		return nil
	}
	var names []string
	for _, x := range others {
		whose := string(x.Owner)
		if x.Project != "" {
			whose = strings.TrimSpace("the project " + x.Project + " " + whose)
		}
		names = append(names, fmt.Sprintf("%s (%s, %s, since %s)", cell(x.Name, 80), x.SessionID, whose, when(x.OpenedAt)))
	}
	return []string{fmt.Sprintf("open in the same repository: %s. When the user wants one agent to keep a project's Epics, `corex project appoint` gives it a Coordinator", strings.Join(names, "; "))}
}

// epicGoal is the goal contract --goal names: a file's path as given, or
// with "-" the text piped in on stdin, read to one byte past app.EpicGoalMax
// so OpenEpicFor refuses an oversized one whole rather than a cut one. Empty
// stdin is refused here: it would leave the Epic with no contract.
func epicGoal(goal string, stdin io.Reader) (file, text string, err error) {
	if goal != "-" {
		return goal, "", nil
	}
	if stdin == nil {
		return "", "", fault.New(fault.Usage, "--goal - reads stdin, and there is none")
	}
	b, err := io.ReadAll(io.LimitReader(stdin, app.EpicGoalMax+1))
	if err != nil {
		return "", "", fault.New(fault.InvalidInput, "read the goal contract from stdin: %v", err)
	}
	if len(b) == 0 {
		return "", "", fault.New(fault.Usage, "--goal - read no goal contract on stdin")
	}
	return "", string(b), nil
}

// readText resolves a body-kind flag that may name @FILE or - for stdin.
func readText(v string, stdin io.Reader) (string, error) {
	if strings.HasPrefix(v, "@") || v == "-" {
		return cli.ReadBody(v, stdin)
	}
	return v, nil
}

// epicClose closes an Epic for the Operator running it, on the user's words (--asked, the named confirmation, checked before anything
// else so a missing one is exit 2 anywhere), and, with --expected-seq and --expected-digest (checked as a pair before any caller
// lookup), only on the published hand-back they name.
func epicClose(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	session := in.Arg("session")
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	if strings.TrimSpace(asked) == "" && !in.DryRun() {
		return cli.Result{}, fault.New(fault.ConfirmationRequired, "closing an Epic kills its Rex session and what its panes show: it needs the user's own words asking for it (--asked)").
			WithHint("relay the user's words verbatim; never write them yourself").
			WithNext("corex epic close " + session + " --asked \"<the user's words>\"")
	}
	// A pin is given by its flags' presence, never by their values: an
	// empty --expected-digest is given, and malformed.
	if in.Has("expected-seq") != in.Has("expected-digest") {
		return cli.Result{}, cli.Usage(c.Cmd, "--expected-seq and --expected-digest go together: the hand_back.seq and hand_back.digest epic show printed")
	}
	var pin app.HandBackPin
	if in.Has("expected-seq") {
		if pin, err = app.ParseHandBackPin(in.Int("expected-seq"), in.Str("expected-digest")); err != nil {
			return cli.Result{}, err
		}
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	res, err := env.CloseEpicFor(c, op, app.CloseRequest{Within: 30 * time.Second, Session: session, Hub: in.Str("hub"), Asked: asked, Force: in.Bool("force"), OpID: in.Str("op-id"), DryRun: in.DryRun(), Expected: pin})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// epicRevive resumes an Epic's agents in place after a Rex restart, for a
// personal agent of a Hub it is linked to or for the user; what it began is
// in data even when part of it failed, which exits 7 (partial_start).
func epicRevive(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	timeout := in.Duration("timeout", 90*time.Second)
	ctx, cancel := within(c, timeout)
	defer cancel()
	res, err := env.ReviveEpic(ctx, c.Getenv, app.ReviveRequest{Session: in.Arg("session"), Asked: strings.TrimSpace(asked),
		OpID: in.Str("op-id"), Timeout: timeout, DryRun: in.DryRun()})
	return epicRevived(res, err, in.Str("op-id"), timeout, op.Personal())
}

// epicRevived is epic revive's answer to what ReviveEpic did: once it typed
// into a block or opened a tab, that is the result even when part of it
// failed (partial_start).
func epicRevived(res app.ReviveResult, err error, opID string, timeout time.Duration, personal bool) (cli.Result, error) {
	next := epicShowNext(res.SessionID, res.Hub, res.Linked, res.NoHub, personal)
	switch {
	case err != nil && !res.Touched():
		return cli.Result{}, err
	case err != nil:
		return cli.Result{Data: res}, partialStart("revive", res.SessionID, opID, next, "part of the Epic %s was revived, then: %v", res.SessionID, app.Classify(err).Message).
			With("cause", app.Classify(err).Code)
	case !res.DryRun && !res.Ready():
		return cli.Result{Data: res}, partialStart("revive", res.SessionID, opID, next, "the Epic %s was revived, but not every agent was adopted within %s; data says what each one's startup showed", res.SessionID, timeout)
	}
	return cli.Result{Data: res}, nil
}

// epicList lists the Epics linked to a Hub: the caller's, or from outside a
// personal agent's pane the one --hub names, the Hub of the personal agent
// --personal names (a filter too), or the default Hub (app.ReadCockpitView).
func epicList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	includeClosed := in.Bool("include-closed")
	if in.Has("closed-within") && !includeClosed {
		return cli.Result{}, cli.Usage(c.Cmd, "--closed-within requires --include-closed")
	}
	var closedWithin time.Duration
	if includeClosed {
		closedWithin = in.Duration("closed-within", app.DefaultClosedWithin)
	}
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	raw, err := env.ReadCockpitView(ctx, c.Getenv, app.CockpitViewRequest{
		Personal:      in.Str("personal"),
		Hub:           in.Str("hub"),
		IncludeClosed: includeClosed,
		ClosedWithin:  closedWithin,
	})
	if err != nil {
		return cli.Result{}, err
	}
	var v app.CockpitView
	if err := json.Unmarshal(raw, &v); err != nil {
		return cli.Result{}, err
	}
	scope := "epic list|" + v.Hub + "|" + string(v.Personal) + "|" + v.SessionID
	if includeClosed {
		scope += "|closed=" + closedWithin.String()
	}
	page, err := cli.Page(v.Epics, in, scope)
	if err != nil {
		return cli.Result{}, err
	}
	if wants(in, "observed") {
		env.ObserveEpics(ctx, page.Items)
	}
	data := epicPage{List: page, Hub: v.Hub, Personal: string(v.Personal), SessionID: v.SessionID, Slots: v.Slots}
	return cli.Result{Data: data, Human: data.text}, nil
}

// epicPage is the list of a Hub's Epics, with whose they are, and its Epic
// worktrees not yet released.
type epicPage struct {
	cli.List[app.CockpitEpic]
	Hub       string         `json:"hub,omitempty"`
	Personal  string         `json:"personal"`
	SessionID string         `json:"session_id"`
	Slots     []app.EpicSlot `json:"slots,omitempty"`
}

// epicShow is a session's view: for a personal agent a linked Epic's, for
// the user in a Rex pane of no agent that pane's session's (ReadSessionView),
// for any other Operator a Hub's Epic's, by name (the cockpit); and for an
// Epic's own lead, whom the guard admits beside the Operator,
// its own session's.
func epicShow(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	session := in.Arg("session")
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	env, op, err := operator(c)
	inPane := err == nil && (op.Personal() || op.User() && op.Loc.Block != "" && session == "")
	var raw json.RawMessage
	if errors.Is(err, app.ErrRefused) || inPane {
		env, loc, err := caller(c)
		if err != nil {
			return cli.Result{}, err
		}
		raw, err = env.ReadSessionView(ctx, loc, session)
		if err != nil {
			return cli.Result{}, err
		}
	} else {
		if err != nil {
			return cli.Result{}, err
		}
		if session == "" {
			return cli.Result{}, cli.Usage(c.Cmd, "name the Epic session to show")
		}
		raw, err = env.ReadCockpitView(ctx, c.Getenv, app.CockpitViewRequest{Session: session, Hub: in.Str("hub"), Personal: in.Str("personal")})
		if err != nil {
			return cli.Result{}, err
		}
	}
	var v app.SessionView
	if err := json.Unmarshal(raw, &v); err != nil {
		return cli.Result{}, err
	}
	if wants(in, "observed") {
		env.ObserveSession(ctx, &v)
	}
	return cli.Result{Data: v, Human: sessionText(v, in.Str("hub"), in.Str("personal"))}, nil
}

// wants reports whether the result of in shows field: --fields names it, or is
// not given.
func wants(in cli.Input, field string) bool {
	return !in.Has("fields") || slices.Contains(strings.Split(in.Str("fields"), ","), field)
}

// epicRefresh rebuilds the lead's session view, keeping or replacing its
// narrative and optional Slice progress snapshot. Input validation happens
// strictly before caller resolution or any disk I/O.
func epicRefresh(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	clearProgress := in.Bool("clear-progress")
	hasProgress := in.Has("progress")
	if hasProgress && clearProgress {
		return cli.Result{}, cli.Usage(c.Cmd, "--progress and --clear-progress are mutually exclusive")
	}
	summary, err := readText(in.Str("summary"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	var progress *store.ProgressInput
	if hasProgress {
		raw, err := cli.ReadJSON(in.Str("progress"), c.Stdin)
		if err != nil {
			return cli.Result{}, err
		}
		parsed, err := store.ParseProgressInput(raw)
		if err != nil {
			help := "corex " + c.Cmd.Name() + " --help"
			return cli.Result{}, fault.New(fault.InvalidInput, "--progress: %v", err).
				With("field", "--progress").With("kind", string(cli.KindJSON)).
				WithHint("run `" + help + "`").WithNext(help)
		}
		progress = &parsed
	}
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	res, err := env.RefreshSessionViewWith(ctx, loc, app.RefreshRequest{
		Summary:       strings.TrimSpace(summary),
		Progress:      progress,
		ClearProgress: clearProgress,
		DryRun:        in.DryRun(),
	})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// epicMessages reads messages of the lead's session by id, each body
// capped (--max-body-bytes) with the whole one spilled to a 0600 file.
func epicMessages(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	read, err := env.ReadSessionMessages(ctx, loc, strings.Split(in.Str("ids"), ","))
	if err != nil {
		return cli.Result{}, err
	}
	msgs := make([]map[string]any, 0, len(read.Messages))
	for _, m := range read.Messages {
		capped, err := blob.Cap(env.Paths.Blobs(), m.Body, in.Int("max-body-bytes"))
		if err != nil {
			return cli.Result{}, err
		}
		row := map[string]any{"ref": m.Ref, "from": m.From, "to": m.To, "thread": m.Thread, "subject": m.Subject, "created": m.Created,
			"kind": m.Kind, "priority": m.Priority, "body": capped.Body, "truncated": capped.Truncated || m.Truncated, "total_bytes": capped.TotalBytes}
		if capped.FullPath != "" {
			row["full_path"] = capped.FullPath
		}
		msgs = append(msgs, row)
	}
	return cli.Result{Data: map[string]any{"messages": msgs, "coverage_gaps": read.CoverageGaps}}, nil
}

// epicGrant is an Epic's notarized grant, its contract digest checked
// again: for the Operator, who names the session (a personal agent one
// linked to it), or for the Epic's own agents, whom the guard admits beside it.
func epicGrant(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	session := in.Arg("session")
	env, _, err := operator(c)
	if errors.Is(err, app.ErrRefused) {
		env, loc, err := caller(c)
		if err != nil {
			return cli.Result{}, err
		}
		g, err := env.ReadGrant(loc, session)
		if err != nil {
			return cli.Result{}, err
		}
		return cli.Result{Data: g, Markdown: g.Markdown}, nil
	}
	if err != nil {
		return cli.Result{}, err
	}
	if session == "" {
		return cli.Result{}, cli.Usage(c.Cmd, "name the Epic session whose grant to read")
	}
	g, err := env.ReadGrantAsOperator(c.Getenv, session)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: g, Markdown: g.Markdown}, nil
}

// epicDiff shows the Operator what an Epic left in its worktree
// (app.EpicDiffOf).
func epicDiff(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	d, err := env.EpicDiffOf(ctx, c.Getenv, app.EpicDiffRequest{Session: in.Arg("session"), Hub: in.Str("hub"), Personal: in.Str("personal"),
		Patch: in.Bool("patch"), PatchMax: in.Int("max-patch-bytes")})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: d, Markdown: d.Markdown}, nil
}

// epicAttention records a manual non-escalating lead flare in the Epic's Hub
// inbox and rings the Hub's personal agent (app.RecordAttention). Input
// validation runs strictly before caller resolution or any disk I/O.
func epicAttention(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	req, err := app.ParseAttention(app.AttentionRequest{
		Reason:  in.Str("reason"),
		Summary: in.Str("summary"),
		DryRun:  in.DryRun(),
	})
	if err != nil {
		return cli.Result{}, err
	}
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 15*time.Second)
	defer cancel()
	res, err := env.RecordAttention(ctx, c.Getenv, req)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// epicAsk keeps a question of the Epic's lead in its Hub's inbox.
func epicAsk(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	question, err := cli.ReadBody(in.Arg("question"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	req, err := app.ParseAsk(app.AskRequest{Question: question, Choices: in.All("choice"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 15*time.Second)
	defer cancel()
	res, err := env.AskUser(ctx, c.Getenv, req)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// epicStop interrupts an Epic's agents and keeps the Epic.
func epicStop(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	res, err := env.StopEpicFor(ctx, op, app.StopRequest{Session: in.Arg("session"), Hub: in.Str("hub"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// epicHandback records the lead's whole final report as its session's
// hand-back, with the artifacts --artifact names snapshot byte for byte
// before anything is recorded (app.SnapshotArtifacts). The caller is looked
// up first, so a refused caller reads no artifact source.
func epicHandback(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	body, err := cli.ReadBody(in.Arg("report"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	var specs []app.ArtifactSpec
	for _, v := range in.All("artifact") {
		s, err := app.ParseArtifact(v)
		if err != nil {
			return cli.Result{}, err
		}
		specs = append(specs, s)
	}
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	req := app.HandBackRequest{Body: body, OpID: in.Str("op-id"), GrantRevision: in.Int("grant-revision"), GrantSHA256: in.Str("grant-sha256")}
	if _, err := env.PreviewHandBackWith(loc, req); err != nil {
		return cli.Result{}, err
	}
	if req.Artifacts, err = app.SnapshotArtifacts(specs); err != nil {
		return cli.Result{}, err
	}
	if in.DryRun() {
		h, err := env.PreviewHandBackWith(loc, req)
		if err != nil {
			return cli.Result{}, err
		}
		return cli.Result{Data: map[string]any{"dry_run": true, "by": h.By, "bytes": len(h.Body), "digest": h.Digest, "artifacts": nonNil(h.Artifacts),
			"grant_revision": h.DeclaredRevision(), "grant_sha256": h.GrantSHA256}}, nil
	}
	ctx, cancel := within(c, 10*time.Second)
	defer cancel()
	h, changed, err := env.RecordHandBackWith(ctx, loc, req)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: map[string]any{"by": h.By, "at": h.At, "bytes": len(h.Body), "seq": h.Seq, "digest": h.Digest, "changed": changed,
		"grant_revision": h.DeclaredRevision(), "grant_sha256": h.GrantSHA256, "artifacts": nonNil(h.Artifacts), "view": "hand_back"}}, nil
}

// epicArtifacts lists the artifact manifests of an Epic's hand-backs, for
// its linked personal agent or the user (app.Artifacts).
func epicArtifacts(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	ms, err := env.Artifacts(ctx, c.Getenv, in.Arg("session"), in.Int("seq"))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: cli.List[store.Manifest]{Items: ms, Total: len(ms)}}, nil
}

// epicMaterialize writes an Epic's artifacts into --into, byte for byte
// (app.Materialize), reported by materializeResult.
func epicMaterialize(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.Materialize(ctx, c.Getenv, app.MaterializeRequest{Session: in.Arg("session"), Into: in.Str("into"), Seq: in.Int("seq"),
		Replace: in.Bool("replace"), DryRun: in.DryRun()})
	return materializeResult(res, err)
}

// materializeResult is the envelope of a materialization. Writing into an
// existing directory is a non-atomic batch, file by file (spec 4.3(8)): it
// is meta.complete=false whenever it wrote, with each file's status in
// data, and so is one that stopped part way. A new directory, created whole,
// a dry run, and a run that found every file as it should be wrote no such
// batch.
func materializeResult(res app.MaterializeResult, err error) (cli.Result, error) {
	if err != nil {
		if len(res.Items) > 0 {
			return cli.Result{Data: res, Incomplete: !res.Complete}, err
		}
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Incomplete: !res.Atomic && res.Changed && !res.DryRun}, nil
}

func epicLink(c *cli.Ctx, in cli.Input) (cli.Result, error) { return linkEpic(c, in, true) }

func epicUnlink(c *cli.Ctx, in cli.Input) (cli.Result, error) { return linkEpic(c, in, false) }

// linkEpic links or unlinks the caller's (a personal agent's) Hub with an
// Epic.
func linkEpic(c *cli.Ctx, in cli.Input, link bool) (cli.Result, error) {
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 10*time.Second)
	defer cancel()
	do := env.Link
	if in.DryRun() {
		do = env.PreviewLink
	}
	l, changed, err := do(ctx, loc, in.Arg("session"), link)
	if err != nil {
		return cli.Result{}, err
	}
	d := map[string]any{"personal_session": l.Personal.SessionID, "epic_session": l.Epic.SessionID, "linked": link, "changed": changed}
	if in.DryRun() {
		d["dry_run"] = true
	}
	return cli.Result{Data: d}, nil
}
