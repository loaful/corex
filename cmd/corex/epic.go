package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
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
		ExpectedGoalSHA256: in.Str("expected-goal-sha256"), Ref: in.Str("ref"),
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
// else so a missing one is exit 2 anywhere), and, with --hand-back, only on the published hand-back it names.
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
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	res, err := env.CloseEpicFor(c, op, app.CloseRequest{Within: 30 * time.Second, Session: session, Hub: in.Str("hub"), Asked: asked, Force: in.Bool("force"), OpID: in.Str("op-id"), DryRun: in.DryRun(), HandBack: in.Int("hand-back")})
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
	if !wants(in, "observed") {
		for i := range page.Items {
			page.Items[i].Observed = nil
		}
	}
	if wants(in, "waits") {
		if err := env.WaitsOf(v.Hub, in.Has("hub"), page.Items); err != nil {
			return cli.Result{}, err
		}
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
	if !wants(in, "observed") {
		v.Observed = nil
	}
	if wants(in, "grant") {
		if err := env.WithGrant(&v); err != nil {
			return cli.Result{}, err
		}
	}
	return cli.Result{Data: v, Human: sessionText(v, in.Str("hub"), in.Str("personal"))}, nil
}

// wants reports whether the result of in shows field: --fields names it, or is
// not given.
func wants(in cli.Input, field string) bool {
	return !in.Has("fields") || slices.Contains(strings.Split(in.Str("fields"), ","), field)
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
		return cli.Result{Data: g, Markdown: grantText(in, g)}, nil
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
	return cli.Result{Data: g, Markdown: grantText(in, g)}, nil
}

// grantText is the grant as its file has it, for a reader who asked for no
// fields.
func grantText(in cli.Input, g app.GrantRead) string {
	if in.Has("fields") {
		return ""
	}
	return g.Markdown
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
	req := app.HandBackRequest{Body: body, OpID: in.Str("op-id"), GrantRevision: in.Int("grant-revision")}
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

// oldClosePin refuses a close of v1.13.0 whose digest is not that of the
// hand-back its seq names: the seq alone, which today's command takes, would
// close on a report the caller did not read.
// oldAmendApprove refuses `epic amend approve` whole: approving a proposal
// am-N is gone, and the next step is the command of today's own help, since
// the caller's words (an am-N, an expected sha) name nothing it takes.
func oldAmendApprove(c *cli.Ctx, was map[string]string, first string) error {
	return fault.New(fault.Usage, "corex epic amend approve is gone: the control plane amends the grant in one phase with `epic amend <session> --base-revision <n>`, and a request am-N grants nothing").
		WithHint("nothing ran: run `corex epic amend --help`").WithNext("corex epic amend --help")
}

func oldClosePin(c *cli.Ctx, was map[string]string, session string) error {
	seq, err := strconv.Atoi(was["expected-seq"])
	if err != nil || was["expected-digest"] == "" || session == "" {
		return nil
	}
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return nil
	}
	if !strings.HasPrefix(session, "session:") {
		if session, err = resolveRef(c, cli.KindSessionID, session); err != nil {
			return nil // the command of today says so
		}
	}
	digest := was["expected-digest"]
	if !strings.Contains(digest, ":") { // v1.13.0 took the bare hex too
		digest = "sha256:" + digest
	}
	return env.CheckHandBackRead(session, app.HandBackPin{Seq: seq, Digest: digest})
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

// epicState prints an Epic's committed state (app.EpicStates): the projection
// a consumer reads, or every Epic of the Hub with --all.
func epicState(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if in.Bool("all") && in.Arg("session") != "" {
		return cli.Result{}, cli.Usage(c.Cmd, "--all reads every Epic of the Hub: it takes no session")
	}
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.EpicStates(ctx, c.Getenv, app.EpicStateRequest{Session: in.Arg("session"), Hub: in.Str("hub"), All: in.Bool("all")})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: epicStatesText(res)}, nil
}

// epicStatesText is an Epic state snapshot as plain text.
func epicStatesText(res app.EpicStatesResult) func(io.Writer) error {
	return func(w io.Writer) error {
		return writeEpicStates(w, res)
	}
}

func writeEpicStates(w io.Writer, res app.EpicStatesResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%d Epic(s) of Hub %s, cursor %d\n", res.Total, cell(res.Hub, 80), res.Cursor)
	for _, v := range res.Items {
		state := ""
		if v.Lifecycle != nil {
			state = v.Lifecycle.State
		}
		fmt.Fprintf(&b, "%s  %s  state seq %d  %d open of %d intervention(s)", cell(v.SessionID, 80), state, v.StateSeq, openCount(v.Interventions), len(v.Interventions))
		if v.Stopped {
			b.WriteString("  stopped")
		}
		b.WriteString("\n")
	}
	b.WriteString("take the changes since the cursor with `corex hub watch --since " + strconv.FormatInt(res.Cursor, 10) + "`\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func openCount(xs []store.Intervention) int {
	n := 0
	for _, x := range xs {
		if x.Status == store.InterventionOpen {
			n++
		}
	}
	return n
}

// epicDelivery drives the publication of the held delivery claim
// (app.DeliveryBegin, DeliveryDispatch, DeliveryObserve): the durable intent
// of the claim, the dispatch fence written before the external call, and the
// remote's authoritative outcome of the attempt the fence named.
func epicDelivery(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	session, hub, opID, dry := in.Arg("session"), in.Str("hub"), in.Str("op-id"), in.DryRun()
	var res app.DeliveryPublicationResult
	switch state := in.Str("state"); state {
	case "intent":
		res, err = env.DeliveryBegin(ctx, c.Getenv, app.DeliveryBeginRequest{Session: session, Hub: hub, ClaimID: in.Str("claim-id"), OpID: opID, DryRun: dry})
	case "dispatched":
		res, err = env.DeliveryDispatch(ctx, c.Getenv, app.DeliveryDispatchRequest{Session: session, Hub: hub, AttemptID: in.Str("attempt-id"), OpID: opID, DryRun: dry})
	case "accepted", "rejected":
		res, err = env.DeliveryObserve(ctx, c.Getenv, app.DeliveryObserveRequest{Session: session, Hub: hub, AttemptID: in.Str("attempt-id"), Outcome: state, OpID: opID, DryRun: dry})
	default:
		return cli.Result{}, fault.New(fault.Usage, "--state is intent, dispatched, accepted, or rejected, not %q", state)
	}
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// epicDeliveryClaim claims the delivery of the Epic's verified hand-back
// (app.DeliveryClaim): one Control-Plane seat's claim while the publication
// is in flight.
func epicDeliveryClaim(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	r := app.DeliveryClaimRequest{Session: in.Arg("session"), Hub: in.Str("hub"), ExpectedSeq: in.Int("expected-seq"),
		ExpectedDigest: in.Str("expected-digest"), OpID: in.Str("op-id"), DryRun: in.DryRun()}
	if in.Has("work-epoch") {
		epoch := int64(in.Int("work-epoch"))
		r.WorkEpoch = &epoch
	}
	res, err := env.DeliveryClaim(ctx, c.Getenv, r)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}
