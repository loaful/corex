package main

import (
	"context"
	"math"
	"sync"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// The registry is the one declaration of every public command: its words,
// argument and flag kinds, tier, guard, examples, and handler. Help, schema,
// validation, and dispatch all come from it.

var (
	harnesses     = []string{"claude", "codex", "agy", "pi"}
	efforts       = core.Efforts
	mailKinds     = []string{"brainstorm", "review_request", "review_response", "question", "answer", "decision", "status", "todo"}
	priorities    = []string{"urgent", "normal", "low"}
	notifyIntents = []string{"wake", "passive"}
)

func f(name string, k cli.Kind, help string) cli.Flag {
	return cli.Flag{Name: name, Value: cli.Value{Kind: k}, Help: help}
}

func b(name, help string) cli.Flag { return f(name, cli.KindBool, help) }

func enum(name string, vals []string, help string) cli.Flag {
	return cli.Flag{Name: name, Value: cli.Value{Kind: cli.KindEnum, Enum: vals}, Help: help}
}

func num(name string, def string, min, max int, help string) cli.Flag {
	return cli.Flag{Name: name, Default: def, Value: cli.Value{Kind: cli.KindInt, Min: min, Max: max}, Help: help}
}

func req(fl cli.Flag) cli.Flag { fl.Required = true; return fl }

func dflt(fl cli.Flag, v string) cli.Flag { fl.Default = v; return fl }

func rep(fl cli.Flag) cli.Flag { fl.Repeat = true; return fl }

// several lets more values follow the first of a repeatable flag.
func several(fl cli.Flag, more func(string) bool) cli.Flag {
	fl.Repeat, fl.More = true, more
	return fl
}

// orWord lets the path fl be word instead, which then names no path.
func orWord(fl cli.Flag, word string) cli.Flag { fl.Enum = append(fl.Enum, word); return fl }

// alias gives fl other names it answers to, such as an older spelling.
func alias(fl cli.Flag, names ...string) cli.Flag {
	fl.Aliases = append(fl.Aliases, names...)
	return fl
}

// occurrenceEpic is the flag that says which Epic the occurrence a command
// names is of, and severalEpics what the command does without it.
func occurrenceEpic() cli.Flag {
	return alias(f("session", cli.KindSessionID, "the Epic the occurrence is of: the session `epic state` shows it under; a program always names it (default: the one Epic of the Hub that has the id)"), "epic")
}

const severalEpics = "an id several Epics of the Hub hold is refused several_epics without --session, naming them in details.candidates (a closed Epic counts); with it no other Epic is looked at: no_intervention when that Epic has no such occurrence, epic_not_linked when it is not the Hub's"

func a(name string, k cli.Kind, required bool, help string) cli.Arg {
	return cli.Arg{Name: name, Required: required, Value: cli.Value{Kind: k}, Help: help}
}

func rest(name string, k cli.Kind, required bool, help string) cli.Arg {
	r := a(name, k, required, help)
	r.Rest = true
	return r
}

func path(words ...string) []string { return words }

var (
	registryOnce sync.Once
	theRegistry  *cli.Registry
)

// registry is the CLI's command set, built and checked once.
func registry() *cli.Registry {
	registryOnce.Do(func() {
		r := &cli.Registry{
			Groups:       groups(),
			Commands:     commands(),
			Renamed:      renamed,
			Moved:        moved,
			OperatorGate: app.OperatorGate,
			UserGate:     app.UserGate,
			OnGuardDenied: func(ctx context.Context, cmd *cli.Command, in cli.Input, getenv func(string) string, err *fault.Error) *fault.Error {
				// A preview, a read-only command (its refusal changed
				// nothing, and the caller hears it), or a command whose
				// refusal writes no state keeps no row, so the Hub wakes
				// only for a refused change; the refusal's hint is the same
				// either way.
				return app.RecordGuardDenied(ctx, cmd.Name(), in.MayPreview() || !cmd.Mutating || cmd.RefusalWritesNoState, getenv, err)
			},
			Classify: app.Classify,
			Resolve:  resolveRef,
		}
		if err := r.Finish(); err != nil {
			panic("registry: " + err.Error())
		}
		theRegistry = r
	})
	return theRegistry
}

// renamed is what corex called a project up to v1.12.0.
var renamed = map[string]string{"desk": "project", "no-desk": "no-project", "from_desk": "from_project", "last_desk": "last_project"}

// moved is what corex took up to v1.13.0 and takes no more.
var moved = []cli.Moved{
	{Path: path("mail", "drain"), Flags: map[string]cli.MovedFlag{"include-body": {Bool: true, Why: "--include-body is gone: a drain always gives the bodies"}}},
	{Path: path("mail", "read"), Flags: idIsArg},
	{Path: path("mail", "reply"), Flags: idIsArg},
	{Path: path("mail", "thread"), Flags: map[string]cli.MovedFlag{
		"id":           {Arg: true, Why: "--id is gone: the thread is an argument"},
		"include-body": {Bool: true, Why: "--include-body is gone: a thread always comes with the bodies"},
	}},
	{Path: path("mail", "trace"), Flags: idIsArg},
	{Path: path("mail", "dlq", "read"), Flags: idIsArg},
	{Path: path("mail", "dlq", "retry"), Flags: idIsArg},
	{Path: path("epic", "messages"), Now: path("mail", "read"), Flags: map[string]cli.MovedFlag{"ids": {Arg: true}}},
	{Path: path("epic", "refresh"), Now: path("epic", "progress"), Object: oldRefresh, Flags: map[string]cli.MovedFlag{
		"input": {JSON: true}, "progress": {JSON: true}, "clear-progress": {Bool: true, To: "clear"}}},
	{Path: path("epic", "handback"), Flags: map[string]cli.MovedFlag{
		"grant-sha256": {Beside: "grant-revision", Why: "--grant-sha256 is gone: corex knows the sha of a revision"}}},
	{Path: path("project", "send"), Flags: map[string]cli.MovedFlag{
		"no-open": {Bool: true, To: "informs", Why: "--no-open is now --informs: a message that only informs the project, asking nothing of it"}}},
	{Path: path("epic", "amend", "approve"), Now: path("epic", "amend"), Check: oldAmendApprove, Flags: map[string]cli.MovedFlag{
		"via":             {Why: "--via is gone: who amends is the seat the records and the process tree give, never a label a caller carries"},
		"expected-sha256": {Why: "approving a proposal am-N is gone: the control plane amends the grant in one phase with `epic amend --base-revision`, and a request am-N grants nothing"}}},
	{Path: path("epic", "close"), Check: oldClosePin, Flags: map[string]cli.MovedFlag{
		"expected-seq":    {To: "hand-back", Why: "--expected-seq and --expected-digest are now --hand-back: a hand-back's text never changes under its seq"},
		"expected-digest": {Beside: "hand-back", Why: "--expected-seq and --expected-digest are now --hand-back: a hand-back's text never changes under its seq"}}},
}

var idIsArg = map[string]cli.MovedFlag{"id": {Arg: true, Why: "--id is gone: the message is an argument"}}

func groups() []cli.Group {
	return []cli.Group{
		{Path: path("agent"), Summary: "agents in this Rex session: list, identity, pane title, roles, summon, retire"},
		{Path: path("mail"), Summary: "AMQ mail as you, through the corex gateway"},
		{Path: path("mail", "dlq"), Summary: "your dead-lettered mail"},
		{Path: path("epic"), Summary: "Epics: open, close, read, and hand back"},
		{Path: path("epic", "amend"), Summary: "Epic grant amendments: the control plane's one-phase revision, and the requests others may ask for: list, show, drop"},
		{Path: path("consult"), Summary: "Hub consults: a consultant in a tab of the live Hub session"},
		{Path: path("hub"), Summary: "the user's Hub directories, and ringing their personal agent"},
		{Path: path("endpoint"), Summary: "a Hub's control-plane seats that are no Rex pane: a personal channel's registered endpoint, and its process binding"},
		{Path: path("project"), Summary: "a Hub's projects: folders where one personal agent works at a time"},
		{Path: path("crew"), Summary: "crews and the briefings their roles get"},
		{Path: path("config"), Summary: "corex's configuration: config.toml and routing.toml, validated and in effect"},
		{Path: path("trust"), Summary: "folder trust for every harness"},
		{Path: path("trust", "root"), Summary: "roots whose projects an Epic or summon trusts on first need"},
		{Path: path("stream"), Summary: "NDJSON streams of agents and mail"},
		{Path: path("logs"), Summary: "corex's runtime logs: list them, read them redacted, export a debug bundle; never writes the state directory"},
		{Path: path("install"), Summary: "corex's hooks, skill, and harness settings"},
		{Path: path("skill"), Summary: "the agent guide, by topic"},
	}
}

func commands() []*cli.Command {
	return []*cli.Command{
		// agent
		{
			Path: path("agent", "list"), Summary: "list the agents of this Rex session (or S): handle, kind, role, tab, state, unread",
			Flags: []cli.Flag{f("session", cli.KindSessionID, "list Rex session S instead of yours"), b("all", "also list departed agents reserved for a resume, and the personal agents ordinary views leave out")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, List: true, DefaultLimit: 50, MaxLimit: 100,
			DefaultFields: []string{"handle", "kind", "role", "tab", "state", "unread"},
			Result:        "a list of agents; --fields takes any core.Agent field (agent_session_id, cwd, block_id, lifecycle, delivery, ...)",
			Guardrails:    []string{"pure read: it never reconciles records or repairs wakers; `agent collect` does"},
			Examples:      []string{"corex agent list", "corex agent list --all --fields handle,block_id,delivery"},
			Run:           agentList,
		},
		{
			Path: path("agent", "env"), Summary: "the AMQ identity of the agent running it (AM_ROOT, AM_ME), its role, and its Rex pane",
			Flags: []cli.Flag{b("sh", "print `export` lines to eval instead of the envelope; on failure it prints `false`, so `eval \"$(… --sh)\" && …` stops")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:     "{AM_ROOT, AM_ME, role, REX_BLOCK, REX_SESSION}",
			Examples:   []string{"corex agent env", `eval "$(corex agent env --sh)"`},
			Guardrails: []string{"--sh is a shell protocol: text on stdout whatever the mode", "--sh exports AM_ROOT and AM_ME only; the environment never claims who the user is"},
			Run:        agentEnv,
		},
		{
			Path: path("agent", "title"), Summary: "show TASK after your role and handle in this pane's label; no TASK clears it",
			Args: []cli.Arg{rest("task", cli.KindSingleLine, false, "the task, a few words; put -- before one that starts with a dash")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, Audience: cli.AudienceAgent,
			Result:   "{label}",
			Examples: []string{`corex agent title "review S1"`, "corex agent title"},
			Run:      agentTitle,
		},
		{
			Path: path("agent", "join"), Summary: "take a role where you stand (and claim a crew for this Rex session), relabel your pane, and get the briefing",
			Args:  []cli.Arg{a("crew", cli.KindCrew, false, "claim this crew for the session; without --role, take its lead")},
			Flags: []cli.Flag{f("role", cli.KindRole, "the role to take")},
			Tier:  cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Doc: true,
			Result:   "{label, crew, briefing, markdown}; --text prints the briefing",
			Examples: []string{"corex agent join --role reviewer", "corex agent join design"},
			Run:      agentJoin,
		},
		{
			Path: path("agent", "summon"), Summary: "send to a peer by handle or role: deliver to a live one, resume a departed one, or start one",
			Args: []cli.Arg{a("target", cli.KindTarget, true, "a handle (claude-02) or a role (reviewer)")},
			Flags: []cli.Flag{
				req(f("subject", cli.KindSingleLine, "the subject (a started peer's task label)")),
				req(f("body", cli.KindBody, "the message (a started peer's brief): text, @FILE, or -")),
				enum("kind", mailKinds, "the amq kind; only question, review_request, todo, and brainstorm start or resume an agent (default: review_request for a reviewer, todo for another role, question for a handle)"),
				f("grant", cli.KindFile, "the user's grant file the brief cites (allows a start; default, for an Epic's lead: the Epic's grant)"),
				f("asked", cli.KindBody, "the user's own words asking for a new agent (allows a start)"),
				enum("harness", harnesses, "the CLI of a start (default: by role)"),
				b("council", "a read-only role (reviewer, architect): one seat per harness of its routing, each asked for SCORE: <n>/10; when any seat cannot be mailed or launched, none is"),
				f("cwd", cli.KindDir, "the directory of a started agent, such as its Slice worktree"),
				b("split", "open a launched agent in a pane beside you, when the human asked"),
				{Name: "news-within", Value: cli.Value{Kind: cli.KindDuration, MaxDuration: "720h"}, Help: "one notice if the agent sends you nothing about this message within this duration (e.g. 20m), as in mail send; with --council, one per seat"},
				dflt(f("timeout", cli.KindDuration, "how long to wait for a launched agent's adoption"), "45s"),
				progressFlag(),
			},
			Tier: cli.TierLaunch, Mutating: true, DryRun: true, Input: true, Audience: cli.AudienceAgent,
			Result: "{action, handles, block, harness, passed_over, startup, ...}; refused exits 3 (cap_reached 5), not adopted exits 7",
			Guardrails: []string{"never from a personal agent; a request kind only; no cycle; depth 2 at most; 6 live agents per session",
				"a new agent needs --asked (the user's words) or --grant, which an Epic's lead has already"},
			Examples: []string{`corex agent summon reviewer --subject "review S1" --body @brief.md --progress S1=review`,
				`corex agent summon claude-02 --subject "question" --body "Which base?" --dry-run`},
			Run: reporting(agentSummon),
		},
		{
			Path: path("agent", "await"), Summary: "wait for the agent started in a block, then report its startup",
			Args:  []cli.Arg{a("block", cli.KindBlockID, true, "the block a summon or epic open started")},
			Flags: []cli.Flag{dflt(f("timeout", cli.KindDuration, "how long to wait: 90s, 2m, or seconds"), "30s")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "the startup; anything but adopted exits 7 (not_adopted) with it in data",
			Examples: []string{"corex agent await block:01a1eac4-f234-7985-8bef-2ea92c753265", "corex agent await block:01a1eac4-f234-7985-8bef-2ea92c753265 --timeout 2m"},
			Run:      agentAwait,
		},
		{
			Path: path("agent", "retire"), Summary: "close finished peers of this Rex session, each once it is at rest: depart it, retire its waker, close its pane",
			Args: []cli.Arg{rest("handle", cli.KindHandle, true, "the peers to retire")},
			Flags: []cli.Flag{dflt(f("timeout", cli.KindDuration, "how long to wait for a peer that still works"), "90s"),
				b("force", "only when the user says so: retire it while it works or holds unread mail that would wake it (non-urgent passive mail does not)")},
			Tier: cli.TierRecoverable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent,
			Result:     "{items: [{handle, retired, block, action, pane, error}]}; one still not at rest exits 5 (busy), one of several that stayed exits 7",
			Guardrails: []string{"never a personal agent, a consultant, an Epic's lead, nor yourself", "--force skips only the busy check, and only the user authorizes it"},
			Examples:   []string{"corex agent retire codex-03", "corex agent retire codex-03 codex-04", "corex agent retire codex-03 --dry-run"},
			Run:        agentRetire,
		},
		{
			Path: path("agent", "collect"), Summary: "reconcile records with Rex and bring back dead wakers (this session in Rex; every record, roster sweep, and bounded history cleanup outside)",
			Tier: cli.TierDestructive, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent,
			Result:     "{scope, session_id} in Rex, or {scope, roster, history} outside; a step that could not settle everything is a warning, and the collect exits 7 partial_failure with it in details.failed; --dry-run adds collect {would_park, would_finish, would_forget, would_drop_reservations, unobserved}; outside Rex roster {would_consider} and history {count, candidates, history_bytes}; in Rex not_previewed",
			Guardrails: []string{"outside Rex, permanently removes retired mailboxes and read/sent history older than 720h or above 100MB per mailbox (unread mail, DLQ, extension data, open obligations, and armed follow-ups stay); inside Rex, reconciles only this session"},
			Examples:   []string{"corex agent collect", "corex agent collect --dry-run"},
			Run:        agentCollect,
		},
		// mail
		{
			Path: path("mail", "send"), Summary: "send mail as you; the gateway decides, then each recipient's waker is checked",
			Flags: []cli.Flag{
				req(f("to", cli.KindHandles, "recipient handles, comma-separated")),
				req(f("subject", cli.KindSingleLine, "the subject")),
				req(f("body", cli.KindBody, "the message: text, @FILE, or -")),
				enum("kind", mailKinds, "the amq kind"),
				enum("priority", priorities, "the priority"),
				enum("notify", notifyIntents, "whether it wakes the recipient (default wake); passive waits for their next drain and never goes with --priority urgent"),
				{Name: "follow-up", Value: cli.Value{Kind: cli.KindDuration, MaxDuration: "720h"}, Help: "notify you if the recipient has not closed or replied after this duration (e.g. 30m)"},
				{Name: "news-within", Value: cli.Value{Kind: cli.KindDuration, MaxDuration: "720h"}, Help: "one notice if the recipient sends you nothing about this message within this duration (e.g. 20m)"},
				enum("reminder-notify", notifyIntents, "notification intent of --follow-up and --news-within notices: wake or passive (default wake)"),
				f("thread", cli.KindThreadID, "the thread; required when --to names more than one distinct handle"),
				f("refs", cli.KindMessageIDs, "related message ids"),
				progressFlag(),
			},
			Tier: cli.TierOutward, Mutating: true, DryRun: true, Input: true, Audience: cli.AudienceAgent,
			Result:     "amq's send result: {id, thread, to, subject, ...}",
			Guardrails: []string{"Epics do not mail each other, and no Epic member mails a personal agent: the Hub's inbox carries what an Epic tells the user"},
			Examples:   []string{`corex mail send --to claude-02 --subject "done" --body "S1 is ready"`, `corex mail send --to codex-01,agy-03 --thread design/cache --kind status --subject "Round 1 ledger" --body @ledger.md`, "cat <<'EOF' | corex mail send --input -\n{\"to\":\"claude-02\",\"subject\":\"done\",\"body\":\"S1 is ready\"}\nEOF"},
			Run:        reporting(mailSend),
		},
		{
			Path: path("mail", "reply"), Summary: "reply to a message in your mailbox",
			Args: []cli.Arg{a("id", cli.KindMessageID, true, "the message to answer")},
			Flags: []cli.Flag{
				req(f("body", cli.KindBody, "the reply: text, @FILE, or -")),
				enum("kind", mailKinds, "the amq kind"),
				enum("priority", priorities, "the priority"),
				enum("notify", notifyIntents, "whether it wakes the recipient (default wake, but passive for a status that answers a status); passive never goes with --priority urgent"),
				f("labels", cli.KindSingleLine, "labels, comma-separated (e.g. done; without --notify a non-urgent done reply wakes the sender of a question, review_request, or todo, and is passive otherwise)"),
				{Name: "follow-up", Value: cli.Value{Kind: cli.KindDuration, MaxDuration: "720h"}, Help: "notify you if the recipient has not closed or replied after this duration (e.g. 30m)"},
				{Name: "news-within", Value: cli.Value{Kind: cli.KindDuration, MaxDuration: "720h"}, Help: "one notice if the recipient sends you nothing about this message within this duration (e.g. 20m)"},
				enum("reminder-notify", notifyIntents, "notification intent of --follow-up and --news-within notices: wake or passive (default wake)"),
				progressFlag(),
			},
			Tier: cli.TierOutward, Mutating: true, DryRun: true, Input: true, Audience: cli.AudienceAgent,
			Result:   "amq's reply result: {id, thread, to, ...}; for a lead's reply to a message from the Hub (operator hub:<seq>), which its inbox keeps: {session_id, hub, inbox_seq, in_reply_to, added, replayed}",
			Examples: []string{`corex mail reply 2026-11-17T18-41-43.284Z_pid65763_92afbd15 --body "yes"`, `corex mail reply 2026-11-17T18-41-43.284Z_pid65763_92afbd15 --labels done --body "finished"`, `corex mail reply 2026-11-17T18-41-43.284Z_pid65763_92afbd15 --body @answer.md --dry-run`},
			Run:      reporting(mailReply),
		},
		{
			Path: path("mail", "read"), Summary: "read messages by id, yours or, as an Epic's lead, any of your session's; it takes none, and an unread one stays unread",
			Args:  []cli.Arg{rest("id", cli.KindMessageID, true, "the messages")},
			Flags: []cli.Flag{num("max-body-bytes", "16384", 1, 262144, "cap each body; the full text spills to a 0600 file named in full_path")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{items: [{id, from, to, subject, thread, kind, priority, created, body, truncated, full_path, total_bytes}], missing: [{id, reason}]}, as mail drain gives them; with one missing, exit 4 with the others in items",
			Examples: []string{"corex mail read 2026-11-17T18-41-43.284Z_pid65763_92afbd15", "corex mail read 2026-11-17T18-41-43.284Z_pid65763_92afbd15 2026-11-17T18-52-03.114Z_pid65801_1b2c3d4e --max-body-bytes 4096"},
			Run:      mailRead,
		},
		{
			Path: path("mail", "drain"), Summary: "take your unread mail, bodies and all: each message the gateway admits is moved to read and receipted",
			Flags: []cli.Flag{
				b("for-turn", "order urgent -> other wake-eligible (full body) -> passive (<=160-char digest + read pointer) before --limit, and report remaining unread counts"),
				num("limit", "20", 1, 100, "at most this many messages"),
				num("max-body-bytes", "16384", 1, 262144, "cap each body; the full text spills to a 0600 file"),
			},
			Tier: cli.TierUndoable, Mutating: true, Audience: cli.AudienceAgent,
			Result: "the messages are data.items (there is no data.messages): [{id, from, to, subject, thread, kind, priority, notify, created, refs, context, moved_to_cur, body, truncated, total_bytes, full_path}] (full_path when the body spilled), with data.total and data.truncated (more unread may wait); with --for-turn, also data.passive digests and data.remaining {urgent, eligible, passive} counts",
			Guardrails: []string{
				"takes what it returns: each message moves to read, so a parser that reads the wrong key loses it; read data.items",
				"to look without taking, `corex mail list --new` (metadata and a 200-character snippet), then `corex mail read <id>`",
				"a todo or review_request it takes becomes your pane's label",
			},
			Examples: []string{"corex mail drain", "corex mail drain | jq -r '.data.items[] | \"\\(.id) \\(.from): \\(.subject)\\n\\(.body)\"'", "corex mail drain --for-turn --limit 10"},
			Run:      mailDrain,
		},
		{
			Path: path("mail", "list"), Summary: "list your mailbox (both unread and read boxes by default): metadata and a cleaned snippet of at most 200 characters",
			Flags: []cli.Flag{b("new", "unread mail only (box=new)"), b("cur", "read mail only (box=cur)"), f("from", cli.KindHandle, "only mail from this sender"), enum("kind", mailKinds, "only this kind")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, List: true,
			HumanFields: []string{"box", "created", "from", "kind", "subject", "id"},
			Result:      "a list of messages {id, from, subject, thread, created, box, snippet} from both new and cur boxes unless --new or --cur is given",
			Examples:    []string{"corex mail list", "corex mail list --new", "corex mail list --cur", "corex mail list --from claude-02 --limit 5"},
			Run:         mailList,
		},
		{
			Path: path("mail", "thread"), Summary: "the messages of a thread in your mailbox you may read, bodies and all",
			Args:  []cli.Arg{a("id", cli.KindThreadID, true, "the thread, such as p2p/alice__bob")},
			Flags: []cli.Flag{num("limit", "20", 1, 100, "at most this many messages"), num("max-body-bytes", "16384", 1, 262144, "cap each body")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{items}; a thread with nothing you may read exits 4 (not_found, kind thread)",
			Examples: []string{"corex mail thread p2p/claude-02__codex-01", "corex mail thread p2p/claude-02__codex-01 --limit 5"},
			Run:      mailThread,
		},
		{
			Path: path("mail", "trace"), Summary: "amq's delivery evidence for a message you may read",
			Args:  []cli.Arg{a("id", cli.KindMessageID, true, "the message")},
			Flags: []cli.Flag{b("follow", "also follow each authorized recipient's delivery, receipt, and replies you may read")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "amq's trace, scoped to what the gateway lets you see",
			Examples: []string{"corex mail trace 2026-11-17T18-41-43.284Z_pid65763_92afbd15", "corex mail trace 2026-11-17T18-41-43.284Z_pid65763_92afbd15 --follow --json"},
			Run:      mailTrace,
		},
		{
			Path: path("mail", "dlq", "list"), Summary: "list your dead letters",
			Flags: []cli.Flag{b("new", "unread dead letters only"), b("cur", "inspected dead letters only")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, List: true,
			HumanFields: []string{"id", "failure_time", "failure_reason", "retry_count", "retry_state", "box", "original_id"},
			Result:      "a list of dead letters, as amq describes them",
			Examples:    []string{"corex mail dlq list", "corex mail dlq list --new"},
			Run:         mailDLQList,
		},
		{
			Path: path("mail", "dlq", "read"), Summary: "read a dead letter and why it failed",
			Args: []cli.Arg{a("id", cli.KindMessageID, true, "the dead letter")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "amq's dead letter",
			Examples: []string{"corex mail dlq read 2026-11-17T18-41-43.284Z_pid65763_92afbd15", "corex mail dlq read 2026-11-17T18-41-43.284Z_pid65763_92afbd15 --text"},
			Run:      mailDLQRead,
		},
		{
			Path: path("mail", "dlq", "retry"), Summary: "move dead letters back to your inbox (they meet the gateway again)",
			Args:  []cli.Arg{a("id", cli.KindMessageID, false, "the dead letter; or --all")},
			Flags: []cli.Flag{b("all", "every dead letter"), b("force", "retry beyond amq's max retries")},
			Tier:  cli.TierRecoverable, Mutating: true, DryRun: true, Audience: cli.AudienceAgent,
			Result:   "amq's retry result; --dry-run: {would, target, handle, force, would_retry: [{id, original_id, failure_reason, failure_time, retry_count, retry_state, box}], held_back: [the same, reason]}",
			Examples: []string{"corex mail dlq retry 2026-11-17T18-41-43.284Z_pid65763_92afbd15", "corex mail dlq retry --all --dry-run"},
			Run:      mailDLQRetry,
		},
		{
			Path: path("mail", "dlq", "purge"), Summary: "delete dead letters for good",
			Flags: []cli.Flag{f("older-than", cli.KindDuration, "only those older than this"), enum("confirm", []string{"purge"}, "the named confirmation: --confirm purge")},
			Tier:  cli.TierDestructive, Mutating: true, DryRun: true, Audience: cli.AudienceAgent,
			Result:     "amq's purge result",
			Guardrails: []string{"unrecoverable: needs --confirm purge (exit 2 confirmation_required without it); -y never confirms"},
			Examples:   []string{"corex mail dlq purge --dry-run", "corex mail dlq purge --older-than 168h --confirm purge"},
			Run:        mailDLQPurge,
		},
		// consult
		{
			Path: path("consult", "open"), Summary: "(the Operator) open a consultant in a new tab of the live Hub session, beside the personal agents",
			Args: []cli.Arg{a("name", cli.KindSingleLine, true, "the consult's name (its tab label)")},
			Flags: []cli.Flag{
				f("cwd", cli.KindDir, "the directory the consultant reads (default: the Hub directory)"),
				enum("harness", harnesses, "the consultant's CLI (default: the consultant role's routing)"),
				req(f("asked", cli.KindBody, "the user's own words asking for the consult")),
				f("brief", cli.KindBody, "the consultant's first prompt: text, @FILE, or - (default: --asked)"),
				f("hub", cli.KindDir, "outside a Hub session: the Hub directory (default: the default Hub)"),
				f("session", cli.KindSessionID, "outside a Hub session: the live Hub session, when several are open"),
				f("op-id", cli.KindOpID, "names this request: a retry replays the consult it opened"),
				dflt(f("timeout", cli.KindDuration, "how long to wait for the consultant's adoption"), "90s"),
			},
			Tier: cli.TierLaunch, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{session_id, window, block, handle, owner_handle, harness, cwd, status, op_id, replayed, passed_over, dry_run}; launched but not adopted exits 7",
			Guardrails: []string{"no live Hub session: exit 4 no_hub_session, nothing launched", "several live Hub sessions: exit 5 with candidates; name one with --session", "the harness keeps its own approvals; a mail approval waits in the consult's tab"},
			Examples:   []string{`corex consult open login-design --cwd ~/projects/x --asked "开个 codex pane 聊聊登录设计" --harness codex --op-id me:consult:login`, `corex consult open q --asked "ask claude about X" --dry-run`},
			Run:        consultOpen,
		},
		{
			Path: path("consult", "list"), Summary: "the consults of a Hub: block, handle, owner, harness, status",
			Flags: []cli.Flag{f("hub", cli.KindDir, "outside a personal agent's pane: the Hub directory (default: the default Hub)"), b("include-closed", "also list closed and exited consults")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator, List: true, DefaultLimit: 50, MaxLimit: 100,
			DefaultFields: []string{"name", "block", "handle", "owner_handle", "harness", "status"},
			Result:        "a list of consults {name, receipt_id, block, window, session_id, handle, owner_handle, harness, cwd, status, op_id, opened_at, closed_at}",
			Examples:      []string{"corex consult list", "corex consult list --include-closed --fields name,block,status,closed_at"},
			Run:           consultList,
		},
		{
			Path: path("consult", "close"), Summary: "(the Operator) close one consult's tab by its block: depart the consultant and close that block only; or dismiss a launch Rex never confirmed",
			Args: []cli.Arg{a("block", cli.KindBlockID, false, "the consult's block, from consult open or consult list")},
			Flags: []cli.Flag{b("force", "only when the user says so: close while the consultant works, holds a draft, or has unread mail that would wake it (non-urgent passive mail does not)"),
				f("receipt", cli.KindMessageID, "instead of a block: dismiss the unbound launch with this receipt_id (consult list --fields name,receipt_id,status)"),
				f("op-id", cli.KindOpID, "instead of a block: dismiss the unbound launch this op id named (uncertain_binding)")},
			Tier: cli.TierRecoverable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{block, receipt_id, handle, action, pane, session_id, dry_run}; action is closed, already_closed, or exited",
			Guardrails: []string{"busy exits 5 unless --force; a moved block or another foreground exits 5 even with --force", "never closes another block or a session",
				"one of <block>, --receipt, --op-id; --receipt and --op-id close no tab, and a bound launch exits 5 (consult_bound)"},
			Examples: []string{"corex consult close block:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "corex consult close block:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run",
				"corex consult close --op-id me:consult-1", "corex consult list --fields name,receipt_id,status"},
			Run: consultClose,
		},
		// epic
		{
			Path: path("epic", "open"), Summary: "(the Operator) open an Epic: a Rex session with its lead, linked to a Hub",
			Args: []cli.Arg{a("name", cli.KindSingleLine, true, "the Epic's name (its Rex session label)")},
			Flags: []cli.Flag{
				req(f("cwd", cli.KindDir, "the repository the Epic's agents work in")),
				f("goal", cli.KindFileOrDash, "the goal contract the lead runs: a file, or - for stdin"),
				f("expected-goal-sha256", cli.KindSHA256, "require --goal contract bytes to match this lowercase SHA-256 digest before opening"),
				f("ref", cli.KindSingleLine, "opaque external reference persisted on lifecycle and state; never parsed by corex"),
				f("asked", cli.KindBody, "the user's own words asking for the Epic"),
				f("crew", cli.KindCrew, "the crew the Epic works as"),
				enum("harness", harnesses, "the lead's CLI"),
				f("hub", cli.KindDir, "the Hub directory to link the Epic to (default: a personal agent's own Hub, else the default Hub)"),
				f("project", cli.KindSingleLine, "the project of that Hub the Epic is for, whose holder hears its reports (default: the one you hold, else none); the holder of a project opens for no other"),
				b("no-project", "the Epic is for no project: for work in a repository of a project with a Coordinator that is none of the project's"),
				f("for", cli.KindSingleLine, "the task the Epic is for, hub:<seq>, or none: in a project with a Coordinator its result goes back to whoever sent the task once the last Epic for it closes"),
				dflt(f("timeout", cli.KindDuration, "how long to wait for the lead"), "90s"),
				f("op-id", cli.KindOpID, "names this request: a retry reconciles the Epic the first run started"),
			},
			Tier: cli.TierLaunch, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{session_id, op_id, replayed, lifecycle_state, lead {role, block, status, handle}, project {name, folder, holder}, for, goal_path, grant_path, ...}; a partial start exits 7 with it in data; project is absent for an Epic of none, and its holder null while nobody is there: the user opens an agent in folder",
			Guardrails: []string{"needs --goal, --asked, or both", "refused before anything starts: a project with no folder (exit 4), another project than the one you hold (other_project), or any Epic by an agent whose project another holds (project_not_held)",
				"a project with a Coordinator (project appoint): only that agent and the user open an Epic for it (exit 5, coordinated), and one for no project in one of its repositories needs --no-project (exit 5, project_repository); project send reaches the Coordinator",
				"in such a project, while tasks sent to it are unanswered, --for is needed (exit 5, task_unnamed, with details.tasks); a task that has its answer is refused (task_answered)",
				"also_open lists the open Epics others of the Hub have in the same repository {session_id, name, owner, project, opened_at}, in a dry run too",
				"the project and the task are part of an --op-id's request: a retry keeps them, and one that names another is a conflict", "each Epic opened shows one desktop notice"},
			Examples: []string{`corex epic open s1 --cwd ~/projects/x --goal goal.md --asked "run the S1 goal"`, `corex epic open s1 --cwd ~/projects/x --asked "fix the login bug" --op-id me:board:epic-7#open --dry-run`},
			Run:      epicOpen,
		},
		{
			Path: path("epic", "close"), Summary: "(the Operator, on the user's words) close an Epic: kill its session, park its agents, unlink it",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic's Rex session")},
			Flags: []cli.Flag{f("asked", cli.KindBody, "the user's own words asking to close it: the named confirmation"), b("force", "close while agents are unsettled or its worktree is kept (never discards git data; check epic diff first so no uncommitted user work is abandoned)"),
				f("hub", cli.KindDir, "only an Epic of this Hub directory"), f("op-id", cli.KindOpID, "names this request: a retry finishes the close"),
				num("hand-back", "", 1, math.MaxInt, "close only on this hand-back, the one you verified: its hand_back.seq from epic show")},
			Tier: cli.TierRecoverable, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{session_id, parked, unlinked, op_id, lifecycle_state, replayed}; --dry-run: would {park: [handle], unlink: [link], slot, slot_release: {outcome: released|ended|kept|uncertain, reason, detail}}",
			Guardrails: []string{"without --asked: exit 2 confirmation_required (a --dry-run needs none: it changes nothing)", "--force skips only the busy and worktree checks (leaving any kept worktree intact on epic list; never bypasses --hand-back or grant-revision fences); once closing is authorized (--asked), Operators and Coordinators need no separate user confirmation to add --force for stopped, wedged, or superseded Epics after checking epic diff",
				"a worktree git-slot would not release (worktree_dirty, worktree_unpushed_commits, worktree_<its code>) or says nothing of (worktree_unchecked) exits 5 before anything ends; epic diff shows it",
				"with --hand-back N, unless the Epic's published hand-back is N when the close is checked, on a retry too, it exits 5 hand_back_mismatch with hand_back and hand_back_seq (the one there is), --force or not; a pinned close records lifecycle.closed_hand_back_seq and lifecycle.closed_hand_back_digest on the closed Epic, while an unpinned close leaves them omitted"},
			Examples: []string{`corex epic close session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --asked "close it"`, `corex epic close session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run`,
				`corex epic close session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --asked "close it" --hand-back 2 --op-id me:close-1`},
			Run: epicClose,
		},
		{
			Path: path("epic", "stop"), Summary: "(the Operator) stop what an Epic's agents are doing and keep the Epic",
			Args:  []cli.Arg{a("session", cli.KindSessionID, true, "the Epic's Rex session")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "only an Epic of this Hub directory")},
			Tier:  cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{session_id, stopped, at_rest, waiting, unknown, working, seq, dry_run}, each a list of handles; --dry-run: stopped are the ones it would interrupt",
			Guardrails: []string{"presses the harness's interrupt key in each pane whose agent is in a turn, which also declines a permission dialog it waits on; never a key at a prompt or on a trust dialog",
				"no doorbell is typed into the Epic's agents until its lead is written to again (hub send, hub reply, or a prompt in its pane); their mail waits",
				"no live lead exits 5 no_live_lead; an agent that did not end its turn exits 5 still_working"},
			Examples: []string{"corex epic stop session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "corex epic stop session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run"},
			Run:      epicStop,
		},
		{
			Path: path("epic", "delivery-claim"), Summary: "(a Control-Plane seat) claim the delivery of an Epic's verified hand-back: one claim while its publication is in flight",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic's Rex session")},
			Flags: []cli.Flag{req(num("expected-seq", "", 1, math.MaxInt, "the hand-back's seq, the one you verified: hand_back.seq from epic show")),
				req(f("expected-digest", cli.KindSingleLine, "the hand-back's digest, the one you verified: hand_back.digest from epic show")),
				num("work-epoch", "", 0, math.MaxInt, "the work epoch the claim is taken under: an automated seat names the Epic's (epic state), the user's shell may omit it; an escalation since refuses it stale_work_epoch"),
				f("hub", cli.KindDir, "only an Epic of this Hub directory"), f("op-id", cli.KindOpID, "names this claim: a retry replays it")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{session_id, seat, handle, state (held), publication_in_flight, work_epoch, hand_back_seq, hand_back_digest, grant_revision, grant_sha256, op_id, replayed, changed, dry_run}",
			Guardrails: []string{"a closed or closing Epic is refused before its hand-back is judged at all (epic_closed, epic_closing)",
				"the hand-back must be the published one you name (stale_hand_back, hand_back_mismatch) and must have been verified against the grant's head revision (stale_hand_back)",
				"an automated seat names --work-epoch (work_epoch_required) and is refused stale_work_epoch when an escalation of any occurrence of the Epic since advanced its work epoch; the user's shell may omit it",
				"while the claim stands a second claim is refused publication_in_flight; the same request again (same --op-id) replays it",
				"a delivery identity that already landed is never claimed again (delivery_landed), and no claim is admitted while a publication attempt is unresolved (publication_unreconciled)",
				"the contract the grant head notarized is checked on disk now: one that moved since is contract_drift",
				"the claim is taken at the claimant's binding (a channel seat's endpoint generation, a pane seat's incarnation) and is void when that binding closes or the Epic changes hands, even back to the same seat; a replay is the claimant's own (another seat's same --op-id is publication_in_flight)",
				"an escalation, an amendment, a new hand-back, or a takeover of the Epic voids the claim in the commit of that event: it stands for nothing then"},
			Examples: []string{`corex epic delivery-claim session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --expected-seq 1 --expected-digest <sha> --work-epoch 0 --op-id me:deliver-1`,
				`corex epic delivery-claim session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --expected-seq 1 --expected-digest <sha> --dry-run`},
			Run: epicDeliveryClaim,
		},
		{
			Path: path("epic", "delivery"), Summary: "(the delivery claim's claimant) write the publication's durable intent, its dispatch fence, or record the remote's outcome: one attempt at a time",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic's Rex session")},
			Flags: []cli.Flag{req(enum("state", []string{"intent", "dispatched", "accepted", "rejected"}, "the transition: intent (the claim's durable pre-dispatch intent, which mints the attempt), dispatched (the fence written before the external call, for that attempt alone), or accepted/rejected (the remote's authoritative outcome of that attempt)")),
				f("claim-id", cli.KindSingleLine, "the claim's token (claim_id from epic delivery-claim): the intent is of that claim and of no other"),
				f("attempt-id", cli.KindSingleLine, "the attempt's token (attempt_id from the intent): the fence and the outcome are of that attempt and of no other"),
				f("hub", cli.KindDir, "only an Epic of this Hub directory"), f("op-id", cli.KindOpID, "names this transition: a retry of the same intent replays it")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{session_id, state, claim_id, attempt, attempt_id, attempt_op_id, remote_outcome, publication_in_flight, work_epoch, claim, landed, pub_outcome, op_id, replayed, changed, dry_run}",
			Guardrails: []string{"the claim's own claimant alone writes the intent and the fence (claim_not_yours for another seat, claimant_gone when its binding closed, no_delivery_claim when none is held); the outcome is recorded whatever the claim's state, for the attempt its dispatch fenced",
				"the intent names the claim it is taken under (claim_mismatch), mints the attempt's token (attempt_id), and a retry with the same --op-id under the same claim replays that attempt (attempt_in_flight for another intent)",
				"the fence is written for the attempt the caller names alone (attempt_mismatch) and is one dispatch right per attempt: dispatched is never re-entered (publication_unreconciled)",
				"the remote's outcome is recorded for the attempt the caller names alone (attempt_mismatch): a late receipt of an earlier attempt settles nothing, and the same outcome again replays (remote_outcome_conflict for the other one)",
				"a delivery identity that already landed is never claimed or dispatched again (delivery_landed); an intent whose claim was voided is dropped in the commit that voided it"},
			Examples: []string{`corex epic delivery session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --state intent --claim-id 3f9a1c0d2e4b5a67 --op-id me:deliver-1`,
				`corex epic delivery session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --state dispatched --attempt-id 7c1e5b9d2a4f6031 --op-id me:deliver-1`,
				`corex epic delivery session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --state accepted --attempt-id 7c1e5b9d2a4f6031 --op-id me:deliver-1`},
			Run: epicDelivery,
		},
		{
			Path: path("epic", "revive"), Summary: "(on the user's words) resume a live Epic's lead and agents in place after a Rex server or machine restart",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic's Rex session")},
			Flags: []cli.Flag{f("asked", cli.KindBody, "the user's own words asking to revive it: logged with the revive"), dflt(f("timeout", cli.KindDuration, "how long to wait for the resumed agents to be adopted"), "90s"),
				f("op-id", cli.KindOpID, "names this request: a retry resumes only what is still down")},
			Tier: cli.TierLaunch, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{session_id, op_id, replayed, lifecycle_state, server_instance, linked, hub, no_hub, stopped, agents: [{handle, kind, role, block, agent_session_id, cwd, model, effort, action, status, reason, note}]}; model and effort are what a resume runs on, those the agent last used or else was launched on; stopped says a stop of the Epic stands, so its agents wait for a message to the lead; agents' action is already_live, resumed_in_place, respawned_window, or (--dry-run) resume_in_place/respawn_window; a partial start exits 7 with it in data",
			Guardrails: []string{"a closed Epic is never revived (exit 5)", "an agent whose block holds another agent's process, a non-shell, or unsent input is refused, not clobbered", "a resumed agent reads its mail and resumes no earlier work unless that mail or the user says so"},
			Examples:   []string{`corex epic revive session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --asked "把 Epic 恢复起来"`, `corex epic revive session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run`},
			Run:        epicRevive,
		},
		{
			Path: path("epic", "list"), Summary: "a Hub's Epics: where each stands, and what waits on the user with the command that comes next",
			Flags: []cli.Flag{
				f("hub", cli.KindDir, "outside a personal agent's pane: the Hub directory (default: the default Hub)"),
				f("personal", cli.KindHandle, "only Epics this personal agent opened or prefers (outside its pane: names its Hub)"),
				b("include-closed", "also include recently closed Epics of the Hub from existing lifecycle.json/view.json (default: live only)"),
				{Name: "closed-within", Value: cli.Value{Kind: cli.KindDuration, MaxDuration: "720h"}, Help: "window for --include-closed (default 24h when --include-closed is set, max 720h; requires --include-closed)"},
			},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator, List: true, FieldModel: epicPage{},
			DefaultFields: []string{"session_id", "name", "project", "stopped", "lifecycle", "narrative", "health", "progress", "observed", "waits"},
			Result:        "a list of Epics {session_id, name, project, stopped, lifecycle, narrative, progress, observed, waits: [{kind, seq, at, text, choices, am_id, words, releases, new_contract, next}]}, and with --fields dir, opened_by, hand_back, goal_path, grant_revision, preferred_personal, has_view; for closed Epics (--include-closed), lifecycle.closed_hand_back_seq and lifecycle.closed_hand_back_digest are set when closed with --hand-back and omitted for unpinned closes; waits is what the user or you owe the Epic, oldest first: a question, a hand_back to verify and close on, an amendment to approve, or attention, each with the command that comes next; progress is what the lead recorded, null when it recorded none; observed is what corex saw since then in the commits and the reviews, absent when nothing: {plan_complete, slices: [{id, title, stage, reported, evidence: {kind, ref, at}}], total_slices, done_slices, counts, percent, since, updated_at, activity: {commits, review_requests, review_answers}}, where reported (what the lead said) and evidence are set on a Slice further on than that; corex takes no Slice for approved or done; opened_by is acp for an Epic an ACP client opened and drives, absent for any other; stopped is true while a stop of the Epic stands (epic stop, or a client's cancel) and absent otherwise, whatever its lifecycle says",
			Examples: []string{
				"corex epic list",
				"corex epic list --include-closed --closed-within 24h --fields session_id,name,lifecycle,progress",
			},
			Run: epicList,
		},
		{
			Path: path("epic", "show"), Summary: "one Epic: where it stands, its hand-back whole, its open requests, and its grant checked",
			Args:  []cli.Arg{a("session", cli.KindSessionID, false, "the Epic session (a personal agent's linked Epic); default yours")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "outside Rex: the Hub the Epic is linked to (default: the default Hub)"), f("personal", cli.KindHandle, "outside Rex: a live personal agent of that Hub")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator", "lead"}, Guard: cli.GuardOperatorOrSelf, Fields: true, FieldModel: app.SessionView{},
			DefaultFields: []string{"session", "as_of", "lifecycle", "stopped", "narrative", "health", "progress", "observed", "obligations", "hand_back", "grant"},
			Result:        "{session, as_of, lifecycle, stopped, narrative, progress, observed, obligations, hand_back: {seq, by, at, body, digest, artifacts, grant_revision}, grant: {revision, grant_sha256, asked, contract, contract_sha256_ok, contract_note, contract_detail, releases, chain_ok}}, which is what verifying and closing an Epic needs; with --fields also members, activity, control_plane, coverage_gaps, goal_path, grant_path, grant_revision, opened_by; progress is what the lead recorded and observed what corex saw since then (as in epic list); stopped is true while a stop of the Epic stands and absent otherwise; text without --fields is a summary",
			Examples:      []string{"corex epic show", "corex epic show --fields members,activity", "corex epic show session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"},
			Run:           epicShow,
		},
		{
			Path: path("epic", "state"), Summary: "an Epic's committed state: lifecycle, stop, declared progress, interventions, and the origin contract; with --all, every Epic of the Hub",
			Args:  []cli.Arg{a("session", cli.KindSessionID, false, "the Epic's session (with --all none)")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"), b("all", "every Epic of the Hub that has a committed state")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{hub, cursor, items: [{schema, session_id, state_seq, updated_at, hub, lifecycle, stopped, origin_contract, origin_contract_sha256, grant_revision, progress, interventions: [{id, kind, severity, status, audience: {tier, owner_target, route_reason, escalate_at, escalated_to_human}, by, incarnation, pane, sources: [{hub, store_id, seq}], amend_id, hand_back_seq, summary, choices, opened_at, resolved_at, resolved_reason}], as_of}], total, as_of}; cursor is the Hub journal cursor read before the states, so the snapshot is never behind it: then take `hub watch --since <cursor>`; origin_contract is revision 1's path and digest, whatever later revisions say; an intervention's id is its occurrence id (kind:occurrence: for an inbox row, the hub directory hashed, the inbox store id, and the seq) and corex alone resolves it, by the object it is about",
			Guardrails: []string{"read-only: nothing is written, and neither Rex nor amq is asked", "not_found when no state was committed for the session"},
			Examples:   []string{"corex epic state", "corex epic state session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "corex epic state --all --hub ~/me"},
			Run:        epicState,
		},
		{
			Path: path("epic", "diff"), Summary: "what an Epic left in its worktree: dirty files, unpushed commits, and the diff since its branch started",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic's Rex session (live or closed)")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "only an Epic worktree of this Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				f("personal", cli.KindHandle, "outside a personal agent's pane: a live personal agent naming the Hub"),
				b("patch", "also include the patch against the branch's start (tracked files)"),
				num("max-patch-bytes", "65536", 1, app.DiffPatchMaxBytes, "cap the patch; a longer one is cut and listed in truncated")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{session_id, worktrees: [{acquisition, state, repo, path, branch, head, base, dirty: [{code, path, from}], unpushed: [{sha, subject}], stat: {files, insertions, deletions, text}, patch, truncated, status: {dirty, unpushed, clean, error}, error}]}; read-only: no fetch, no lock, no hook; unpushed is what no remote-tracking ref reaches as of the last fetch; not_found when the Epic has no worktree slot left in scope",
			Guardrails: []string{"needs git 2.41 or later", "reads only the Epic worktree slots not yet released that epic list shows this caller", "lists are cut at 200 entries and the patch at --max-patch-bytes, each named in truncated"},
			Examples:   []string{"corex epic diff session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --text", "corex epic diff session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --patch --max-patch-bytes 200000"},
			Run:        epicDiff,
		},
		{
			Path: path("epic", "progress"), Summary: "(the Epic's lead) say which stage each Slice is at, and how the whole stands, for the user to see",
			Args: []cli.Arg{rest("slice", cli.KindSingleLine, false, "ID=STAGE or ID=STAGE:TITLE, such as S1=review; the stages are "+store.Stages)},
			Flags: []cli.Flag{
				f("summary", cli.KindBody, "how the whole stands, in your words: text, @FILE, or -"),
				several(f("branch", cli.KindSingleLine, "ID=BRANCH: the branch a Slice is on; more may follow it, S1=x/s1 S2=x/s2"), isBranch),
				rep(f("note", cli.KindSingleLine, "ID=NOTE: a line about a Slice, such as why it is blocked")),
				rep(f("drop", cli.KindSingleLine, "ID: a Slice that is no part of the plan any more")),
				enum("plan", []string{"open", "complete"}, "open while Slices are still to be named, so no percent is shown (default: complete, or as it was)"),
				f("goal-id", cli.KindSingleLine, "an id for the goal"),
				b("replace", "the Slices named are all there are: forget the others, and what was recorded of these"),
				b("clear", "forget every Slice recorded"),
			},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Input: true, Fields: true, FieldModel: progressResult{}, Audience: cli.AudienceAgent, Roles: []string{"lead"},
			Result: "{session_id, as_of, narrative, progress: {plan_complete, slices: [{id, title, stage, branch, note}], total_slices, done_slices, counts, percent, revision, updated_at}, label}; label is the Slice in hand, now on your pane",
			Guardrails: []string{
				"only the Slices you name change; with none, the view is rebuilt and shown as it is",
				"the same report goes with the message that changes a stage: --progress on mail send, mail reply, agent summon, and epic handback",
				"only the session's live lead writes its view; other agents are refused",
			},
			Examples: []string{
				`corex epic progress "S1=implementing:Read the file" "S2=queued:Write it" --branch S1=feat/s1-read`,
				`corex epic progress S1=done S2=implementing --summary "S1 is merged; S2 is in hand"`,
				`corex epic progress S2=blocked --note "S2=waits for the key"`,
			},
			Run: epicProgress,
		},
		{
			Path: path("epic", "grant"), Summary: "the Epic's notarized grant at its head revision: the words and the contract, the chain and the contract's sha256 checked again",
			Args: []cli.Arg{a("session", cli.KindSessionID, false, "the Epic session; default yours")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator", "lead", "member"}, Guard: cli.GuardOperatorOrMember, Fields: true, FieldModel: app.GrantRead{},
			DefaultFields: []string{"session_id", "revision", "grant_path", "grant_sha256", "asked", "words", "releases", "contract", "contract_sha256", "contract_sha256_ok", "contract_note", "contract_detail", "chain_ok"},
			Result:        "{session_id, revision, grant_path, grant_sha256, asked, words, releases, contract, contract_sha256, contract_sha256_ok, contract_note, contract_detail, chain_ok}, and with --fields relayed_by, relayed_role, relayed_at, proposal, approval, chain: [{revision, path, sha256, am_id, approved_via, ok, note}], markdown; authority needs chain_ok and, for a contract, contract_sha256_ok; contract_note is words_only (no contract) or drift; proposal is null for revision 1, and approval is null for revision 1 and for a revision the control plane amended in one phase (approved_via control_plane in the chain)",
			Examples:      []string{"corex epic grant", "corex epic grant session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --text"},
			Doc:           true,
			Run:           epicGrant,
		},
		{
			Path: path("epic", "amend"), Summary: "(the control plane) amend a running Epic's grant in one phase: the next revision, on the words and the base revision it read; any other Operator only asks for it",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic, linked to the Hub")},
			Flags: []cli.Flag{
				f("goal", cli.KindFileOrDash, "a complete new goal contract that names the old one in supersedes:, a file or - for stdin; any change to OUTPUT, BOUNDARIES, or DONE WHEN needs one"),
				f("asked", cli.KindBody, "the user's own words asking for the change"),
				rep(f("release", cli.KindSingleLine, "<item>=<target>: the exact Reserved: line or Blocked on me entry, and the exact content it is released for")),
				num("base-revision", "", 1, math.MaxInt, "the grant head the control plane read: the revision is made on it, and a head that moved is stale_base"),
				f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				f("op-id", cli.KindOpID, "names this amendment: a retry with the same input replays it (default: a fresh auto:<hex>, returned as op_id)"),
			},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{mode, session_id, hub, base_revision, base_grant_sha256, revision, grant_path, grant_sha256, contract, contract_sha256, proposal_sha256, words, releases, relayed_by, relayed_role, relayed_at, amended_at, voided, notice {sent, lead, msg_id, reason}, op_id, replayed}; mode is committed (the control plane made the revision, voided lists the requests it decided) or request (no seat of the Hub: am_id, proposal_sha256, seq of the request kept in the Hub inbox, which grants nothing); --dry-run shows the revision or request that would be made, and needs neither --op-id nor content",
			Guardrails: []string{"needs --goal, --asked, --release, or more than one; words or releases alone never edit the contract",
				"the control plane amends on the head it read: --base-revision is required and a moved head is a conflict (stale_base)",
				"any other admitted Operator only asks: the request am-N grants nothing until the control plane amends, and requests on one base asking for the same change coalesce into one card",
				"a closed Epic is a conflict (epic_closed); a contract that moved is contract_drift; a contract with a SCOPE: or MODE: line is refused (OUTPUT: artifact|commit|branch|review)",
				"the same --op-id with other input is a conflict (op_id_reused)"},
			Examples: []string{`corex epic amend session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --goal goal-v2.md --asked "直接合进 main" --base-revision 2 --op-id me:amend-1`,
				`corex epic amend session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --release "Reserved: merging to main=repo acme/widgets PR 12 base main head 0a1b2c3" --asked "merge PR 12" --base-revision 2 --op-id me:amend-2 --dry-run`},
			Run: epicAmend,
		},
		{
			Path: path("epic", "amend", "list"), Summary: "the amendment requests of a Hub's Epics: the pending ones, or with --all every one",
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				alias(f("session", cli.KindSessionID, "only this Epic's amendments"), "epic"), b("all", "every amendment, approved, dropped, and void included")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{items: [{am_id, session_id, hub_dir, base_revision, base_grant_sha256, proposed_by, proposed_role, proposed_at, op_id, words, releases, contract_sha256, source_goal_path, proposal_sha256, state, state_at, revision, reason, intact}]}; state is proposed, approved, dropped, or void",
			Examples: []string{"corex epic amend list", "corex epic amend list --session session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --all"},
			Run:      epicAmendList,
		},
		{
			Path: path("epic", "amend", "show"), Summary: "one amendment and its diff from its base revision, every DONE WHEN command in full",
			Args:  []cli.Arg{a("am", cli.KindAmendID, true, "the amendment, am-<n>")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator, Doc: true,
			Result:   "{am_id, session_id, ..., proposal_sha256, state, intact, base {revision, contract, contract_sha256, contract_sha256_ok, words}, sections: [{section, old, new, changed}], goal, markdown}; sections are GOAL, CONTEXT, OUTPUT, BOUNDARIES, DONE WHEN",
			Examples: []string{"corex epic amend show am-7", "corex epic amend show am-7 --text"},
			Run:      epicAmendShow,
		},
		{
			Path: path("epic", "amend", "drop"), Summary: "(the Operator) drop a pending amendment request: removing authority needs no approver",
			Args:  []cli.Arg{a("am", cli.KindAmendID, true, "the amendment, am-<n>")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)")},
			Tier:  cli.TierRecoverable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{am_id, session_id, hub, state, changed}",
			Guardrails: []string{"an approved or void amendment is a conflict; a dropped one again is changed:false"},
			Examples:   []string{"corex epic amend drop am-7", "corex epic amend drop am-7 --dry-run"},
			Run:        epicAmendDrop,
		},
		{
			Path: path("epic", "attention"), Summary: "(an Epic lead) flag the Hub that this Epic needs attention, non-escalating and capped",
			Flags: []cli.Flag{
				req(enum("reason", app.AttentionReasons, "why the Hub is needed: blocked, stalled, or in_pane_reply")),
				f("summary", cli.KindSingleLine, "optional short untrusted note (at most 300 characters), quoted in the Hub inbox"),
			},
			Tier: cli.TierOutward, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"lead"},
			Result: "{session_id, hub, by, seq, reason, subject, summary, added, replayed, dry_run}",
			Guardrails: []string{
				"verified live Epic lead only (design chair included); members, personal agents, bare REX_BLOCK, nested, ambiguous, and foreign callers are refused (exit 3)",
				"Hub-less Epics fail with no_hub (exit 5); closing or closed Epics fail with epic_closed (exit 5)",
				"at most 3 distinct lead_flag_* rows since the Epic's latest external input; a 4th exits 5 cap_reached (replays are checked before the cap; hand-backs do not refill the budget)",
				"non-escalating: grants, approves, proposes, and releases nothing; never replaces a final blocked epic handback",
			},
			Examples: []string{
				`corex epic attention --reason in_pane_reply --summary "user replied approve for am-7 in pane"`,
				`corex epic attention --reason blocked --summary "waiting on Hub decision for reserved merge" --dry-run`,
			},
			Run: epicAttention,
		},
		{
			Path: path("epic", "ask"), Summary: "(an Epic lead) ask the user a question, with choices they may pick by number",
			Args:  []cli.Arg{a("question", cli.KindBody, true, "the question: text, @FILE, or -")},
			Flags: []cli.Flag{rep(f("choice", cli.KindSingleLine, "an answer they may pick by its number, in order; at most 20"))},
			Tier:  cli.TierOutward, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"lead"},
			Result: "{session_id, hub, by, seq, question, choices, added, replayed, dry_run}",
			Guardrails: []string{
				"verified live Epic lead only, as for epic attention (exit 3); no_hub and epic_closed exit 5",
				"kept in the Hub's inbox (attention, subject lead_question) and rung; end your turn after it: the answer arrives as the Operator's message",
				"the user may answer in other words than the choices; the same question again before anything is said to the Epic is replayed",
				"at most 8 questions since the Epic's latest external input (exit 5 cap_reached)",
				"in a run-goal run, ask what the contract says to ask; any other call it reserves goes under Blocked on me in the hand-back",
			},
			Examples: []string{
				`corex epic ask "Which database should the service use?" --choice PostgreSQL --choice SQLite`,
				`corex epic ask @question.md --dry-run`,
			},
			Run: epicAsk,
		},
		{
			Path: path("epic", "handback"), Summary: "(an Epic lead, when its run ends) record its whole final report as the session's hand-back",
			Args: []cli.Arg{a("report", cli.KindBody, true, "the report: text, @FILE, or -")},
			Flags: []cli.Flag{rep(f("artifact", cli.KindArtifact, "REL=@SRC: a byte-for-byte artifact (design Epics); at most 16, 256 KiB each, 1 MiB in all")),
				f("op-id", cli.KindOpID, "names this hand-back: a retry is changed:false, another hand-back under it is a conflict"),
				num("grant-revision", "", 1, 1000000, "the grant revision you verified DONE WHEN against (default 1)"),
				progressFlag()},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"lead"},
			Result: "{by, at, bytes, seq, digest, changed, grant_revision, grant_sha256, artifacts: [{name, sha256, bytes}], view}",
			Guardrails: []string{"a new hand-back replaces the last; it is kept in the Hub's inbox once, which rings the Hub's personal agent",
				"a hand-back below the grant's head (epic grant) records nothing and exits 5 stale_grant with head_revision and next_action: verify under the head first",
				"the same report under another declared revision is a new hand-back: a new seq under a new op id, a conflict under the old one",
				"the same report with the same artifact bytes again is changed:false; artifacts that changed are a new seq",
				"a symbolic link, directory, device, or FIFO as an artifact source is invalid_input"},
			Examples: []string{"corex epic handback @hand-back.md --progress S2=done", "corex epic handback @hand-back.md --grant-revision 2", "corex epic handback @report.md --artifact spec.md=@/tmp/design/spec.md --artifact 01-cache.md=@/tmp/design/01-cache.md"},
			Run:      reporting(epicHandback),
		},
		{
			Path: path("epic", "artifacts"), Summary: "the artifact manifests an Epic's hand-backs carry",
			Args:  []cli.Arg{a("session", cli.KindSessionID, true, "the Epic session")},
			Flags: []cli.Flag{num("seq", "0", 0, 1000000, "one revision (0: the latest)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "a list of manifests {session_id, seq, by, at, report_digest, artifacts: [{name, sha256, bytes}]}",
			Examples: []string{"corex epic artifacts session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "corex epic artifacts session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --seq 2"},
			Run:      epicArtifacts,
		},
		{
			Path: path("epic", "materialize"), Summary: "write an Epic's artifacts into a directory, byte for byte",
			Args:  []cli.Arg{a("session", cli.KindSessionID, true, "the Epic session")},
			Flags: []cli.Flag{req(f("into", cli.KindOutDir, "the directory to write")), num("seq", "0", 0, 1000000, "one revision (0: the latest)"), b("replace", "replace files that changed locally")},
			Tier:  cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{session_id, seq, into, changed, atomic, complete, items: [{name, sha256, bytes, status}]}; writing into an existing directory is a non-atomic batch, meta.complete=false",
			Guardrails: []string{"a file changed since it was last materialized is a conflict (exit 5) and nothing is written, unless --replace", "a symbolic link in --into's path is invalid_input"},
			Examples:   []string{"corex epic materialize session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --into ./design --dry-run", "corex epic materialize session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --into ./design --seq 2"},
			Run:        epicMaterialize,
		},
		{
			Path: path("epic", "link"), Summary: "(a personal agent) link an Epic to this session's Hub: its view, its hand-backs, and the Operator's word to its lead go through the link",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic session")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"personal"},
			Result:   "{personal_session, epic_session, changed}",
			Examples: []string{"corex epic link session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "corex epic link session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run"},
			Run:      epicLink,
		},
		{
			Path: path("epic", "unlink"), Summary: "(a personal agent) revoke such a link",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic session")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"personal"},
			Result:   "{personal_session, epic_session, changed}",
			Examples: []string{"corex epic unlink session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "corex epic unlink session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run"},
			Run:      epicUnlink,
		},
		// hub
		{
			Path: path("hub", "list"), Summary: "the Hub directories: ME_HUB, else config.toml hub_dirs, else ~/me",
			Tier: cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{items: [{path, source}], configured, config}",
			Examples: []string{"corex hub list", "corex hub list --text"},
			Run:      hubList,
		},
		{
			Path: path("hub", "inbox"), Summary: "what a Hub's Epics told the Operator: hand-backs, waits on the user, lead departures, the Operator's own messages, messages to the Hub's projects, and the events of the user's programs (hub notify), kept whether or not a personal agent was live",
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				num("since", "", 0, 1000000000, "the first entries after this seq (a page's next_since, good only with its store_id), 0 for the oldest (default: the newest entries)"),
				f("wait", cli.KindDuration, "wait up to this long for an entry when there is none"),
				alias(f("session", cli.KindSessionID, "only this Epic's entries: an Epic of the Hub"), "epic"),
				enum("kind", []string{"handback", "attention", "operator", "amendment", "notice", "message"}, "only entries of this kind"),
				num("limit", "20", 1, 1000, "at most this many entries")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{hub, store_id, items: [{schema, seq, at, epic, hub_key, kind, msg_id, thread, subject, hand_back_seq, digest, body, in_reply_to, project, to, from_project, asked, amend_id, amend_state, grant_revision, grant_sha256, by, dedupe_key, on_the_way, reply}], next_since, truncated}, in order of seq; truncated says entries are left out: later ones after --since, older ones without it; store_id, on every page, is an opaque id of the store the seqs number: keep it with next_since, and when a page has another one, numbering started over, so read again from --since 0; kind is handback, attention, operator, amendment, notice (an event of no Epic: epic and by are empty, subject its ref, body its summary), or message (to the project it names, or an answer to one, to project or the agent to; epic is empty, by its sender, from_project the project that one held, asked the user's words); an amendment entry's amend_state is proposed, approved, dropped, or void, and grant_revision the revision an approval made; its dedupe_key is amendment:<session>:<am-N>:<state>; a handback entry's optional grant_revision and grant_sha256 are the revision its lead declared (absent: undeclared, counted as r1)",
			Examples: []string{"corex hub inbox", "corex hub inbox --since 12", "corex hub inbox --hub ~/me --wait 5m --kind handback"},
			Run:      hubInbox,
		},
		{
			Path: path("hub", "watch"), Summary: "the ordered changes of a Hub's Epics after a cursor: what `epic state`'s snapshot is kept current by",
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				num("since", "", 0, 1000000000, "the cursor of the last change read: 0 for every change the journal holds"),
				num("limit", "0", 0, 1000, "at most this many changes (0 for all of them)")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{hub, since, changes: [{schema, seq, at, session, rev, out_seq, kind, event, opened, resolved, escalated, updated, extras}], next_cursor, gap}; the changes are in journal order, each the very next after since; a cursor the journal no longer holds is a gap, with no changes and next_cursor the journal's last: take `epic state --all` and start again from its cursor; every change is an edge seen once, in cursor order (the cursor is the dedupe): what it opens, resolves, escalates, or updates is the record of that edge; rev only says whether a copy of that Epic is already at least as new (rev not newer than the state_seq held: no re-read; newer, or none held: re-read `epic state <session>`); a change may name an Epic the Hub no longer holds (unlinked after the commit), which the scoped read refuses and the consumer drops; an event is a stable code (intervention_opened, _resolved, _escalated, _routed, _reported); the journal carries changes, not the Epic's facts: epic state has those",
			Guardrails: []string{"read-only: nothing is written, and neither Rex nor amq is asked", "a gap is never a partial page: either the changes are every one after the cursor, or gap is true"},
			Examples:   []string{"corex hub watch", "corex hub watch --since 12", "corex hub watch --since 12 --limit 100 --hub ~/me"},
			Run:        hubWatch,
		},
		{
			Path: path("hub", "send"), Summary: "(the Operator) a new message to an Epic's lead, kept in the Hub's inbox and mailed to the lead as a control directive",
			Args: []cli.Arg{a("session", cli.KindSessionID, true, "the Epic, linked to the Hub")},
			Flags: []cli.Flag{req(f("body", cli.KindBody, "the message: text, @FILE, or -")), f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				f("op-id", cli.KindOpID, "names this message: a retry sends it once")},
			Tier: cli.TierOutward, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{hub, seq, epic, lead, msg_id, thread, control, replayed}; control is hub:<seq>, the directive's request id, which its subject names",
			Guardrails: []string{"only an Epic linked to the Hub, with a live lead", "the same --op-id with another message is a conflict"},
			Examples:   []string{`corex hub send session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --body "also cover the logout path"`, `corex hub send session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --body @note.md --op-id me:note-3 --dry-run`},
			Run:        hubSend,
		},
		{
			Path: path("hub", "reply"), Summary: "(the Operator) answer an entry of the Hub's inbox: its Epic's lead, on its thread, or whoever sent a message to a project",
			Args: []cli.Arg{{Name: "seq", Required: true, Value: cli.Value{Kind: cli.KindInt, Min: 1, Max: 1000000000}, Help: "the inbox entry answered"}},
			Flags: []cli.Flag{req(f("body", cli.KindBody, "the answer: text, @FILE, or -")), f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				enum("kind", []string{"progress", "answer", "question", "cannot"}, "what this reply asks of the sender of a task: progress (a word on the way: kept and readable, ringing nobody while the project has a Coordinator), answer (settles the task), question (the sender must answer; rings it), cannot (the task cannot be done; settles it and rings it); without it a word on the way while an Epic is open for the task, else an answer"),
				f("op-id", cli.KindOpID, "names this answer: a retry sends it once; a fenced reply needs it"),
				f("expect-store-id", cli.KindSingleLine, "with --expect-intervention and --expect-stopped: fence the reply to the occurrence it was asked about — the inbox store that numbered the entry answered (refused stale_source when the inbox began again, which numbers the same seq another entry)"),
				f("expect-intervention", cli.KindSingleLine, "the intervention occurrence the entry raised (its id in epic state): refused stale_source when the entry raised another"),
				enum("expect-stopped", []string{"stopped", "running"}, "the Epic's stop as it was seen: stopped (this answer ends it) or running: refused stopped_changed when the Epic's stop is not that one now")},
			Tier: cli.TierOutward, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{hub, seq, epic, lead, msg_id, thread, in_reply_to, control, replayed, intervention, source, claim, claimed}; of a message to a project: epic, lead, and thread are empty, and the answer went to project {name, folder, holder}, to the agent to, or, with neither, to the user's desktop (shown), with on_the_way true while the task stays unsettled and reply the form it took (progress, question, cannot; absent for a settled answer); of an entry that raised an intervention a reply resolves (a lead's question or flag): intervention its occurrence id, source {hub, store_id, seq} the entry as selected, claim what became of the answer to it (sending: kept, not delivered; confirmed: the lead has it; uncertain: its delivery was attempted and not reconciled), and claimed whether this answer is the one that claimed the occurrence — one answer per occurrence, so an earlier answer claiming it means this one sent nothing; a retry of the same request (same op id, entry, body, fence) replays its receipt whatever the Epic's stop is now, and the same op id with another request is refused op_id_reused",
			Guardrails: []string{"only an entry of an Epic still linked to the Hub, with a live lead, or a message to a project", "one answer per occurrence: the first reply to claim a lead's question or flag answers it; another gets that answer's claim state and sends nothing",
				"an answer without --op-id is named by the occurrence it answers: the same command again after a send that proved undelivered sends it again, and a delivery whose outcome is not known is never posted to twice (relay_delivery_pending)",
				"a fenced reply (--expect-store-id, --expect-intervention, --expect-stopped with --op-id) is refused stale_source when the entry is not the one it names (another store numbers it, or it raised another intervention — a message included) and stopped_changed when the Epic's stop is not the one it expected, before anything is kept, lifted, or mailed; --dry-run verifies the fence without settling an inbox store (store_unsettled when it never was) and writes nothing",
				"the holder of a project answers the messages to its own; an agent that does not hold its project answers none (project_not_held)",
				"to a task an open Epic is for (epic open --for) it is a word on the way (on_the_way): the last such Epic to close answers it; once a task of a project with a Coordinator has its answer, another exits 5 task_answered",
				"--kind only answers a task (a message to a project): a reply to anything else exits 5 no_task", "a word on the way (progress) rings the sender only when the project has no Coordinator to look after it; question, cannot, and a settled answer ring whoever asked"},
			Examples: []string{`corex hub reply 12 --body "yes, merge it"`, `corex hub reply 12 --body @answer.md --op-id me:answer-12 --dry-run`},
			Run:      hubReply,
		},
		{
			Path: path("hub", "take"), Summary: "(a personal agent) take over an Epic of this session's Hub whose owner is gone, and be rung for its reports from then on, or, with --request, have the result of a task whose sender is gone come to you; with neither, list the Epics that wait with no live owner",
			Args: []cli.Arg{a("session", cli.KindSessionID, false, "the Epic to take")},
			Flags: []cli.Flag{b("force", "only when the user says so: take it from an owner that is live, which is told"),
				num("request", "", 1, 1000000000, "the inbox number of a task sent to a project: its result comes to you, or to the project you hold, instead of its sender"),
				f("asked", cli.KindBody, "the user's own words for it: with --force they take an Epic out of a project that has a Coordinator, or a result from a sender that is there"),
				f("hub", cli.KindDir, "the Hub directory whose Epics to list (default: a personal agent's own Hub, else the default Hub)")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "with a session: {session_id, name, hub, owner, project, last_owner, last_project, taken_from, told (of a take from a live owner), changed, hand_back, contract: {revision, words, path, sha256_ok, text, note, detail}, questions: [{seq, at, by, question, choices}], amendments}: its latest report whole, what its lead runs, and what is still open (answer a question with hub reply <seq>); without one: {items: [{session_id, name, project, last_owner, waits: [{seq, at, kind, subject, amend_id}]}], total, truncated}; with --request: {hub, request {seq, at, by, from_project, subject, epics}, owner, project, last_owner, last_project, taken_from, told, changed}",
			Guardrails: []string{"only a personal agent of the Hub the Epic is linked to takes it; listing is open to any Operator", "a live owner is refused (exit 5, owner_live), named in details.owner, unless --force",
				"the holder of a project takes it for that one, named in project; an agent whose project another holds takes none (exit 5, project_not_held)",
				"an Epic a client program opened (client_epic) or that is closed (epic_closed) is not taken", "taking an Epic you own changes nothing and returns the same",
				"an Epic of a project with a Coordinator is only that agent's to take (exit 5, coordinated); on the user's words an agent of no project takes it with --force --asked, and the holder of another project never",
				"--request: a sender that is there keeps its result (exit 5, asker_live) unless --force --asked; a task that has its answer is refused (task_answered)"},
			Examples: []string{"corex hub take", "corex hub take session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run", "corex hub take session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "corex hub take --request 12"},
			Run:      hubTake,
		},
		{
			Path: path("hub", "claim"), Summary: "(a seat of the Hub) take the one claim on an open occurrence: no other seat holds it, and the human queue is not pushed while it stands",
			Args: []cli.Arg{a("intervention", cli.KindSingleLine, true, "the occurrence: its id as `epic state` names it, unique within its Epic alone")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				occurrenceEpic()},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{hub, session, intervention, seat, state, work_epoch, expires_at, changed, dry_run}; state is active once the claim is taken up, or the state the occurrence's claim has now when the claim changed nothing",
			Guardrails: []string{severalEpics,
				"a seat of the Hub's, or the user's (intervention): an agent no seat speaks for holds no occurrence", "one claim at a time: a claim another seat holds and has not let run out is refused intervention_claimed",
				"an occurrence in the human queue is refused intervention_escalated, and one resolved already_resolved", "the claim is taken under the occurrence's work epoch: an escalation clears it and advances the epoch",
				"the claim is taken up on the offer the occurrence opened with, at the binding it names: none is no_offer, another seat's claim_not_yours, another binding of the endpoint stale_generation, another process of the handle stale_incarnation"},
			Examples: []string{"corex hub claim lead_question:hub-12", "corex hub claim lead_question:hub-12 --session session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --dry-run"},
			Run:      hubClaim,
		},
		{
			Path: path("hub", "escalate"), Summary: "(a seat of the Hub) hand an open occurrence to the human queue in one commit: work epoch advanced, claim cleared, handoff attached, one delivery slot chosen",
			Args: []cli.Arg{a("intervention", cli.KindSingleLine, true, "the occurrence: its id as `epic state` names it, unique within its Epic alone")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				occurrenceEpic(),
				req(f("summary", cli.KindBody, "what the human queue is asked: text, @FILE, or -")),
				f("choices", cli.KindSingleLine, "the choices offered, comma-separated"), f("blocked", cli.KindSingleLine, "what blocks it, comma-separated"),
				f("checks", cli.KindSingleLine, "the checks it rests on, comma-separated"), b("checks-ok", "the checks passed"),
				num("hand-back-seq", "", 0, 1000000000, "the hand-back the handoff rests on"), f("hand-back-digest", cli.KindSingleLine, "that hand-back's digest")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{hub, session, intervention, work_epoch, escalated, handoff, delivery, changed, dry_run}; delivery is the slot chosen ({endpoint, generation, attempt, state, chosen_at, expires_at}): chosen is not sent, the endpoint's begin CAS comes first",
			Guardrails: []string{severalEpics,
				"a seat of the Hub's, or the user's (intervention)", "an escalation leaves a handoff: --summary is required", "the escalation is one commit: work_epoch advances, the claim is cleared, escalated_to_human is set, the handoff attached, and the delivery slot chosen",
				"the work epoch it advances refuses a worker holding the epoch from before (stale_work_epoch)"},
			Examples: []string{`corex hub escalate lead_question:hub-12 --summary "needs the user's call on the release" --checks-ok`, `corex hub escalate lead_question:hub-12 --session session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --summary @handoff.md --blocked "the tag is the user's" --dry-run`},
			Run:      hubEscalate,
		},
		{
			Path: path("hub", "delivery"), Summary: "(the endpoint of the slot) report its attempt on the one delivery slot of an open occurrence: the begin CAS before anything leaves, then accepted or uncertain",
			Args: []cli.Arg{a("intervention", cli.KindSingleLine, true, "the occurrence: its id as `epic state` names it, unique within its Epic alone")},
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				occurrenceEpic(),
				req(enum("state", []string{store.SlotBegun, store.SlotAccepted, store.SlotUncertain}, "what the endpoint says of the attempt: begun (the begin CAS: the slot is still this endpoint's, the occurrence is still open, and the binding is the generation it was chosen under), accepted (it went out), or uncertain (it may have, and the endpoint cannot say)")),
				f("selection", cli.KindSingleLine, "the slot's selection token as you observed it (epic state, hub watch): the begin is of that choice and of no other"),
				f("ref", cli.KindSingleLine, "the endpoint's own reference for what it sent")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{hub, session, intervention, endpoint, generation, selection, attempt, state, ref, begun_at, changed, dry_run}",
			Guardrails: []string{severalEpics,
				"only the endpoint the slot was chosen for, at the generation it was chosen under, reports it (delivery_not_yours, stale_generation)",
				"the begin names the selection token of the slot it observed (delivery_slot_moved): a slot chosen again since is another choice, and the begin of the one before it sends nothing",
				"the begin is refused (delivery_not_eligible) when the endpoint reports itself held or unreachable, or its notify scope no longer covers the occurrence",
				"an occurrence resolved before the begin is already_resolved: the begin CAS then sends nothing", "one attempt at a time: begun again is the same attempt, and accepted or uncertain is reported of an attempt that was begun",
				"an uncertain attempt is reconciled as that attempt, never sent to a second endpoint"},
			Examples: []string{"corex hub delivery hand_back:1 --session session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --state begun --selection 3f9a1c0d2e4b5a67", `corex hub delivery hand_back:1 --session session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --state accepted --ref msg-31`},
			Run:      hubDelivery,
		},
		{
			Path: path("hub", "add"), Summary: "list DIR in config.toml hub_dirs",
			Args: []cli.Arg{a("dir", cli.KindDir, true, "the Hub directory")},
			Tier: cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{path, config, changed, hub_dirs}",
			Examples: []string{"corex hub add ~/me", "corex hub add ~/me --dry-run"},
			Run:      hubAdd,
		},
		{
			Path: path("hub", "remove"), Summary: "drop DIR from config.toml hub_dirs",
			Args: []cli.Arg{a("dir", cli.KindPath, true, "the Hub directory, which may be deleted already")},
			Tier: cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{path, config, changed, hub_dirs}",
			Examples: []string{"corex hub remove ~/old-hub", "corex hub remove ~/old-hub --dry-run"},
			Run:      hubRemove,
		},
		{
			Path: path("hub", "notify"), Summary: "keep an Inbox entry, Timer tick, or feed transition in the Hub's inbox and show it on the desktop; rings no agent",
			Flags: []cli.Flag{req(f("ref", cli.KindRef, "inbox:<id>, timer:<id>, or feed:<source>:<cursor>")), req(f("event-id", cli.KindEventID, "the event's id: a repeat adds no row")),
				f("hub", cli.KindDir, "the Hub whose inbox keeps it (default: the default Hub)"),
				f("summary", cli.KindSingleLine, "a one-line hint: the row's body and the notice's text, untrusted data")},
			Tier: cli.TierOutward, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{status: kept|notified, hub, seq, shown, ref, event_id, deduped}; shown is false while the notice is owed (the desktop is off or failed), and a repeat or a sweep of the Hub shows it; notified: an older corex told it, and the inbox does not hold it",
			Guardrails: []string{"with no Hub configured and no --hub it fails (exit 5, no_hub)", "an event id told for another ref is a conflict (exit 5)"},
			Examples:   []string{"corex hub notify --ref inbox:42 --event-id inbox-42", `corex hub notify --ref timer:7 --event-id timer-7-1 --summary "standup in 5" --dry-run`},
			Run:        hubNotify,
		},
		// endpoint
		{
			Path: path("endpoint", "register"), Summary: "(the user) declare an endpoint of a Hub: a personal channel that is no Rex pane, and what it is told",
			Args: []cli.Arg{a("id", cli.KindHandle, true, "the endpoint's id in the Hub, a handle's shape")},
			Flags: []cli.Flag{req(f("hub", cli.KindDir, "the Hub directory the endpoint belongs to")), f("label", cli.KindSingleLine, "a few words naming it"),
				b("human-surface", "the user answers at this endpoint (a personal assistant they talk to), which the delivery slot may offer a notice"),
				enum("notify", []string{app.NotifyAll, app.NotifyOwned, app.NotifyNone}, "what the endpoint is told: all of its Hub's occurrences, the ones it owns, or none (default)"),
				num("priority", "0", -1000, 1000, "the user's preference among the endpoints a delivery slot may pick: the higher, the sooner chosen (the notify scope ranks first)")},
			Tier: cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{endpoint: {endpoint_id, hub_key, hub_dir, label, state, generation, process, opened_at, closed_at, revoked_at, registered_at, human_surface, notify, priority}, changed, dry_run}",
			Guardrails: []string{"the user's own shell's alone (cli.TierUser): an agent is refused user_only", "registering an endpoint the user revoked registers it again; it takes no binding until then"},
			Examples:   []string{"corex endpoint register notes --hub ~/me --notify all --human-surface", "corex endpoint register notes --hub ~/me --dry-run"},
			Run:        endpointRegister,
		},
		{
			Path: path("endpoint", "revoke"), Summary: "(the user) take an endpoint of a Hub back: its seat ends, and its binding with it",
			Args:  []cli.Arg{a("id", cli.KindHandle, true, "the endpoint's id in the Hub")},
			Flags: []cli.Flag{req(f("hub", cli.KindDir, "the Hub directory the endpoint belongs to"))},
			Tier:  cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{endpoint: {endpoint_id, hub_key, hub_dir, label, state, generation, process, opened_at, closed_at, revoked_at, registered_at, human_surface, notify}, changed, dry_run}",
			Guardrails: []string{"the user's own shell's alone (cli.TierUser): an agent is refused user_only", "a revoked endpoint takes no binding until it is registered again"},
			Examples:   []string{"corex endpoint revoke notes --hub ~/me", "corex endpoint revoke notes --hub ~/me --dry-run"},
			Run:        endpointRevoke,
		},
		{
			Path: path("endpoint", "open"), Summary: "(a seat of the Hub) bind a running process to an endpoint: every command descending from it speaks for the endpoint's Hub",
			Args:  []cli.Arg{a("id", cli.KindHandle, true, "the endpoint's id in the Hub")},
			Flags: []cli.Flag{req(f("hub", cli.KindDir, "the Hub directory the endpoint belongs to")), num("pid", "", 1, 1000000000, "the process to bind (default: this one)")},
			Tier:  cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{endpoint: {endpoint_id, hub_key, hub_dir, label, state, generation, process, opened_at, closed_at, revoked_at, registered_at, human_surface, notify}, changed, dry_run}; process is the pid and start time the binding names",
			Guardrails: []string{"only the user or a seat of the Hub opens a binding of it", "the endpoint must be registered and not revoked (no_endpoint, endpoint_revoked)", "the binding is the endpoint's next generation; the same process bound again changes nothing"},
			Examples:   []string{"corex endpoint open notes --hub ~/me --pid 12345", "corex endpoint open notes --hub ~/me --dry-run"},
			Run:        endpointOpen,
		},
		{
			Path: path("endpoint", "close"), Summary: "(a seat of the Hub) end an endpoint's binding: its seat speaks for nothing until it is opened again",
			Args:  []cli.Arg{a("id", cli.KindHandle, true, "the endpoint's id in the Hub")},
			Flags: []cli.Flag{req(f("hub", cli.KindDir, "the Hub directory the endpoint belongs to"))},
			Tier:  cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{endpoint: {endpoint_id, hub_key, hub_dir, label, state, generation, process, opened_at, closed_at, revoked_at, registered_at, human_surface, notify}, changed, dry_run}",
			Guardrails: []string{"only the user or a seat of the Hub closes a binding of it", "the endpoint stays registered; closing one that is not open changes nothing"},
			Examples:   []string{"corex endpoint close notes --hub ~/me", "corex endpoint close notes --hub ~/me --dry-run"},
			Run:        endpointClose,
		},
		{
			Path: path("endpoint", "report"), Summary: "(the endpoint's own seat) report what an endpoint says of itself: whether it can be reached now and why not, and when the human last spoke at it",
			Args: []cli.Arg{a("id", cli.KindHandle, true, "the endpoint's id in the Hub")},
			Flags: []cli.Flag{req(f("hub", cli.KindDir, "the Hub directory the endpoint belongs to")),
				enum("reachable", []string{"true", "false", "unknown"}, "whether the endpoint can be reached now: true, false (with --hold-reason), or unknown (cannot say, which does not block a slot)"),
				f("hold-reason", cli.KindSingleLine, "why the endpoint is not reachable now (a locked screen, a wait on the owner); empty clears it"),
				f("last-human-at", cli.KindSingleLine, "when the human last spoke at it, RFC 3339")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{endpoint: {endpoint_id, hub_key, hub_dir, label, state, generation, process, opened_at, closed_at, revoked_at, registered_at, human_surface, notify, priority, reachable, hold_reason, last_human_at}, changed, dry_run}",
			Guardrails: []string{"only the endpoint's own seat, or the user, reports it: another seat's report is refused", "an unreachable endpoint with a hold reason is passed over by the delivery slot, and a slot chosen for it before is moved by the Hub's sweep", "corex runs no platform probe of its own: what the endpoint's adapter reports is all it knows"},
			Examples:   []string{"corex endpoint report notes --hub ~/me --reachable=false --hold-reason screen_locked", "corex endpoint report notes --hub ~/me --reachable=true --hold-reason screen_locked --dry-run"},
			Run:        endpointReport,
		},
		{
			Path: path("endpoint", "run"), Summary: "(a seat of the Hub) bind this process to an endpoint and run a command in its place: it and everything it starts speak for the endpoint's Hub",
			Args:  []cli.Arg{a("id", cli.KindHandle, true, "the endpoint's id in the Hub"), rest("cmd", cli.KindSingleLine, true, "the command, after --")},
			Flags: []cli.Flag{req(f("hub", cli.KindDir, "the Hub directory the endpoint belongs to"))},
			Tier:  cli.TierUndoable, Mutating: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "the command's own output: this process is replaced by it",
			Guardrails: []string{"only the user or a seat of the Hub runs a command as the endpoint's seat", "the endpoint must be registered and not revoked", "the binding is the endpoint's next generation"},
			Examples:   []string{"corex endpoint run notes --hub ~/me -- notes start", "corex endpoint run notes --hub ~/me -- /bin/sh -c 'corex epic list'"},
			Run:        endpointRun,
		},
		{
			Path: path("endpoint", "list"), Summary: "the endpoints of a Hub: each one's state, generation, the process it bound, and whether that process is still the one it bound",
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: the seat's own Hub, else the default Hub)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{hub, items: [{endpoint_id, hub_key, hub_dir, label, state, generation, process, opened_at, closed_at, revoked_at, registered_at, human_surface, notify, live}], total}",
			Examples: []string{"corex endpoint list --hub ~/me", "corex endpoint list --text"},
			Run:      endpointList,
		},
		// project
		{
			Path: path("project", "list"), Summary: "the projects of a Hub: each folder directly under its projects directory, the personal agent that holds it, its open Epics, and the messages nothing has answered",
			Flags: []cli.Flag{f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				f("project", cli.KindSingleLine, "only this project")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator, List: true, FieldModel: cli.List[app.ProjectView]{},
			Result:     "a list of {name, folder, holder, page, missing, appointed: {since, by, asked, repos, harness, model, effort}, epics: [{session_id, name, lifecycle_state, waits: [{seq, at, kind, subject, amend_id}]}], messages: [{seq, at, by, from_project, subject, asked, epics}]}; holder is the live agent that holds the project, null for nobody, page the folder's CLAUDE.md, which corex does not read, epics the project's open Epics, each with the inbox entries nothing has answered, messages those sent to the project that nothing has answered (hub reply <seq>), with, in a project with a Coordinator, the user's words (asked) and the open Epics for it, missing true for a project whose folder is gone while Epics still belong to it or messages wait there, and appointed the user's word that the project has a Coordinator, absent for one that has none",
			Guardrails: []string{"pure read: a holder that is gone counts as nobody, and its record is left to the next adoption or `agent collect`"},
			Examples:   []string{"corex project list", "corex project list --hub ~/me --text"},
			Run:        projectList,
		},
		{
			Path: path("project", "appoint"), Summary: "(the user, or a personal agent on their words) give a project a Coordinator: whoever holds the project is it, now and later",
			Args: []cli.Arg{a("project", cli.KindSingleLine, true, "the project: a folder directly under the Hub's projects directory, by name")},
			Flags: []cli.Flag{rep(orWord(f("repo", cli.KindPath, "a directory in a repository of the project, once for each: needed the first time, adds later; `none` says that the project has none (./none names a folder of that name)"), app.NoRepository)),
				enum("harness", harnesses, "the CLI a Coordinator is opened on (default: [role.coordinator] in routing.toml)"),
				f("model", cli.KindSingleLine, "its model"),
				enum("effort", efforts, "its reasoning effort"),
				b("replace", "open a new agent now though one holds the project: that one holds it no more, and its tab stays"),
				f("asked", cli.KindBody, "the user's own words asking for it: the named confirmation"),
				f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{hub, project {name, folder, holder}, appointed {since, by, asked, repos, harness, model, effort}, coordinator {status, handle, harness, model, effort, reason, detail, next_action}, changed}; coordinator.status is here (who held the project is it), opened, starting (still, after 45 s), or not_opened with why; changed is false when the record says all of it already",
			Guardrails: []string{"without --asked: exit 2 confirmation_required", "the first time without --repo: exit 2, with the repositories the project's Epics worked in in details.repos",
				"the agent that holds the project is not restarted: it is the Coordinator from now on, and is told so at the user's next prompt to it; --harness, --model, and --effort are for the ones opened later, unless --replace",
				"with nobody there it opens one, in a tab of a Rex session of the Hub, and so it does again after one that did not start"},
			Examples: []string{`corex project appoint site --repo ~/projects/site --asked "give site a coordinator"`, `corex project appoint notes --repo none --asked "one for notes too" --dry-run`},
			Run:      projectAppoint,
		},
		{
			Path: path("project", "dismiss"), Summary: "(the user, or a personal agent on their words) end it: the project has no Coordinator any more",
			Args: []cli.Arg{a("project", cli.KindSingleLine, true, "the project, by name")},
			Flags: []cli.Flag{f("asked", cli.KindBody, "the user's own words asking for it: the named confirmation"),
				f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)")},
			Tier: cli.TierUndoable, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{hub, project {name, folder, holder}, changed, epics: [{session_id, name, lifecycle_state, waits}], tasks: [{seq, at, by, from_project, subject, epics, outcome, to}]}; changed is false for a project that has none; epics are the open ones, which stay the project's; a task's outcome is returned (it went back to its sender undone) or carried (an Epic goes on, its sender was told, and its result still comes)",
			Guardrails: []string{"without --asked: exit 2 confirmation_required", "it closes no tab and no Epic: the agent there is a personal agent from now on"},
			Examples:   []string{`corex project dismiss site --asked "site needs no coordinator any more"`, `corex project dismiss site --asked "end it" --dry-run`},
			Run:        projectDismiss,
		},
		{
			Path: path("project", "send"), Summary: "(the Operator) write to a project of the Hub: kept in the Hub's inbox, it rings the project's holder; with nobody there it opens the Coordinator of a project that has one, or else shows on the desktop once and waits for the next agent",
			Args: []cli.Arg{a("project", cli.KindSingleLine, true, "the project: a folder directly under the Hub's projects directory, by name")},
			Flags: []cli.Flag{req(f("body", cli.KindBody, "the message, in your words: text, @FILE, or -")),
				f("asked", cli.KindBody, "the user's own words behind it, when there are any: shown apart from yours"),
				b("informs", "only informs the project: no answer is asked, no Coordinator is opened, no ten-minute clock starts, and it is not listed as unanswered"),
				f("hub", cli.KindDir, "the Hub directory (default: a personal agent's own Hub, else the default Hub)"),
				f("op-id", cli.KindOpID, "names this message: a retry sends it once")},
			Tier: cli.TierOutward, Mutating: true, Idempotent: true, DryRun: true, Input: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{hub, seq, project {name, folder, holder}, coordinator {status, handle, harness, model, effort, reason, detail, next_action}, shown, replayed}; coordinator.status is none for a project that has no Coordinator (with project.holder null the user opens an agent in project.folder), here, opened, starting (still, after 45 s), vacant (--informs, or kept before the appointment), or not_opened with why; shown says the desktop showed the message; its answer (hub reply <seq>) rings the project you hold, or you when you have none, and shows on the user's desktop for anyone else; with --informs the message asks for no answer, starts no clock and is never listed as unanswered",
			Guardrails: []string{"a name that is no project exits 4 not_found; the project you hold exits 5 own_project", "an Epic's agents write to no project (exit 6)", "the same --op-id with another message is a conflict",
				"exit 0 says that the message is kept, whatever coordinator says: never send it again for that", "an agent is opened at most once for a message, and never for an answer", "in a project with a Coordinator, a message with neither an answer nor an Epic after ten minutes is told to you and the desktop once; opening an Epic for the task (epic open --for hub:<seq>) or taking over the Epic the task names by its session id (hub take <session>) stops the clock; --informs starts none"},
			Examples: []string{`corex project send site --body "the API moved to v2; the page still calls v1" --asked "tell site"`, `corex project send site --body @note.md --op-id me:note-3 --dry-run`},
			Run:      projectSend,
		},
		// crew
		{
			Path: path("crew", "list"), Summary: "the crews (claimed by a Rex session), their leads and members, and the roles of a session of no crew",
			Flags: []cli.Flag{f("cwd", cli.KindDir, "the directory whose crews apply (default: the current one)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, List: true,
			Result:   "a list of crews {name, lead, members, roles, layer, conventions, purpose}, and roles",
			Examples: []string{"corex crew list", "corex crew list --cwd ~/projects/x --fields name,lead"},
			Run:      crewList,
		},
		{
			Path: path("crew", "show"), Summary: "the briefing an agent taking a role gets: conventions, role prompt, routing; changes nothing",
			Args:  []cli.Arg{a("crew", cli.KindCrew, false, "the crew; without --role, its lead")},
			Flags: []cli.Flag{f("role", cli.KindRole, "the role"), f("cwd", cli.KindDir, "the directory whose crews apply (default: the current one)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Doc: true,
			Result:   "{crew, role, lead, members, routing, markdown}; --text prints the markdown",
			Examples: []string{"corex crew show design --text", "corex crew show --role reviewer"},
			Run:      crewShow,
		},
		// config
		{
			Path: path("config", "show"), Summary: "the configuration in effect: config.toml's Hub directories as they resolve, the crews layers, and every role's merged routing",
			Flags: []cli.Flag{f("cwd", cli.KindDir, "the directory whose crews apply (default: the current one)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:     "{cwd, config: {file, exists, hub_dirs: [{entry, path, ok, why}]}, hub, layers, routing: [{role, table, layer, file, harnesses, explicit: [{harness, model, effort}]}]}; explicit tables apply only with --harness",
			Guardrails: []string{"pure read; a config.toml or routing.toml that does not read fails it (exit 5, invalid_config): run `config validate`"},
			Examples:   []string{"corex config show --text", "corex config show --cwd ~/projects/x --fields routing"},
			Fields:     true,
			Run:        configShow,
		},
		{
			Path: path("config", "validate"), Summary: "check config.toml and every routing.toml in effect, strictly, as the commands that read them do",
			Flags: []cli.Flag{f("cwd", cli.KindDir, "the directory whose crews apply (default: the current one)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:     "{ok, cwd, files: [{file, kind, layer, status: ok|absent|warn|invalid, error, problems}]}; exit 5 invalid_config when a file does not read",
			Guardrails: []string{"pure read; a listed Hub directory that resolves to nothing is a warning, not a failure"},
			Examples:   []string{"corex config validate", "corex config validate --cwd ~/projects/x --text"},
			Run:        configValidate,
		},
		// trust
		{
			Path: path("trust", "check"), Summary: "each harness's folder-trust verdict for DIR, and the agy settings derived for it",
			Args: []cli.Arg{a("dir", cli.KindDir, true, "the directory")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{dir, verdicts, settings, note}",
			Examples: []string{"corex trust check .", `agy --settings "$(corex trust check . --fields settings --json | jq -r .data.settings)"`},
			Fields:   true,
			Run:      trustCheck,
		},
		{
			Path: path("trust", "grant"), Summary: "the user's \"yes, I trust this folder\" for every harness at once",
			Args: []cli.Arg{rest("dir", cli.KindDir, true, "the directories")},
			Tier: cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{items: per-directory results}; one that fails does not stop the rest: exit 7 partial_failure when some failed, the first failure's own error when all did",
			Examples: []string{"corex trust grant ~/projects/x", "corex trust grant ~/projects/x --dry-run"},
			Run:      trustGrant,
		},
		{
			Path: path("trust", "list"), Summary: "every folder-trust grant corex holds, with its live state in Claude's and Codex's stores; changes nothing",
			Tier: cli.TierRead, Audience: cli.AudienceAgent, List: true, FieldModel: cli.List[trust.GrantState]{},
			Result:   "a list of grants {root, source: explicit|root:<R>, at, exists, claude: trusted|absent, codex: trusted|untrusted|absent|not_git, root_declared: for a root:<R> grant whether R is still declared, else null}; a store that cannot be read fails it; --text is a table",
			Examples: []string{"corex trust list", "corex trust list --fields root,claude,codex"},
			Run:      trustList,
		},
		{
			Path: path("trust", "revoke"), Summary: "take back corex's folder-trust grant for each DIR: from its book, and from Claude's and Codex's stores",
			Args: []cli.Arg{rest("dir", cli.KindPath, true, "the directories, matched by project root; a project deleted already by its path as granted")},
			Tier: cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result: "{items: per-directory results {dir, root, status: revoked|would_revoke|failed, source, claude, codex: revoked|absent, note}}; a failed directory exits as trust grant's does",
			Guardrails: []string{
				"symmetric with trust grant: it also clears a Claude or Codex trust you gave before corex's grant, since the book does not record who set a key",
				"never writes Codex's trust_level = \"untrusted\", which is your own \"no\"; Antigravity's and Pi's files are never written (their trust came per session from the grant)",
				"a project a declared root still covers is granted again by the next Epic or summon there (the item's note) until `corex trust root remove` drops the root",
			},
			Examples: []string{"corex trust revoke ~/projects/x", "corex trust revoke ~/projects/x --dry-run"},
			Run:      trustRevoke,
		},
		{
			Path: path("trust", "root", "list"), Summary: "the declared trust roots",
			Tier: cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{items: [{path, ...}]}",
			Examples: []string{"corex trust root list", "corex trust root list --text"},
			Run:      trustRootList,
		},
		{
			Path: path("trust", "root", "add"), Summary: "declare roots whose projects an Epic or summon trusts on first need",
			Args: []cli.Arg{rest("dir", cli.KindDir, true, "the roots (never / or the home directory)")},
			Tier: cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{items: the roots afterwards}",
			Examples: []string{"corex trust root add ~/projects", "corex trust root add ~/projects --dry-run"},
			Run:      trustRootAdd,
		},
		{
			Path: path("trust", "root", "remove"), Summary: "drop declared roots; what they granted stays granted unless --revoke",
			Args:  []cli.Arg{rest("dir", cli.KindPath, true, "the roots, which may be deleted already")},
			Flags: []cli.Flag{b("revoke", "also revoke the grants the removed roots made (source root:<root>), as trust revoke does")},
			Tier:  cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{items: the roots afterwards, grants: [{root, source}] the removed roots made; with --revoke each also {status: revoked|would_revoke, claude, codex: revoked|absent, note}}",
			Examples: []string{"corex trust root remove ~/projects", "corex trust root remove ~/projects --revoke --dry-run"},
			Run:      trustRootRemove,
		},
		// stream
		{
			Path: path("stream", "events"), Summary: "stream this Rex session's agents and mail as schema:1 NDJSON frames; read-only",
			Flags: []cli.Flag{f("session", cli.KindSessionID, "watch Rex session S"), b("tab", "watch your tab only"), b("all", "watch every agent of the server")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Stream: true,
			Result:   "an envelope on a failure before it connects; schema:1 frames after (snapshot, upsert, remove, event, heartbeat); 130/143 on SIGINT/SIGTERM",
			Examples: []string{"corex stream events", "corex stream events --all"},
			Run:      streamEvents,
		},
		{
			Path: path("stream", "panel"), Summary: "the user's panel: stream events of a session plus its panel field",
			Flags: []cli.Flag{f("session", cli.KindSessionID, "watch Rex session S")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator, Stream: true,
			Result:   "as stream events, with a panel field on the snapshot and panel upserts",
			Examples: []string{"corex stream panel", "corex stream panel --session session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"},
			Run:      streamPanel,
		},
		// logs
		{
			Path: path("logs", "list"), Summary: "the files in <state>/logs: name, kind, size, modified; metadata only",
			Tier: cli.TierRead, Audience: cli.AudienceAgent, List: true, DefaultLimit: 50, MaxLimit: 100,
			Result:     "a list of {name, kind, handle, session, size, modified}; kind is hooks, watchdog, summon, blocked, revive, trust, waker (with handle), watch (with session), crash, rotated (a .1 generation), or other",
			Guardrails: []string{"read-only: it creates, locks, and rotates nothing; a missing logs directory is an empty list", "symlinks and directories are skipped"},
			Examples:   []string{"corex logs list", "corex logs list --fields name,kind,size --json"},
			Run:        logsList,
		},
		{
			Path: path("logs", "show"), Summary: "lines of the logs (default: every file), redacted, oldest first",
			Args: []cli.Arg{rest("name", cli.KindSingleLine, false, "log files by name, as logs list shows them")},
			Flags: []cli.Flag{
				f("since", cli.KindSingleLine, "lines since a duration ago (2h, 30m, 3d) or an RFC 3339 time; a line with no time is kept when its file changed since"),
				f("grep", cli.KindSingleLine, "lines holding TEXT, ignoring case (matched on the redacted text)"),
				f("handle", cli.KindHandle, "the waker log <H>.log, plus JSON lines whose handle is H"),
				num("tail", "200", 1, 10000, "the last N matching lines over all files, by time"),
			},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator, RefusalWritesNoState: true,
			Result:     "{items: [{file, line, at, text}], total: lines matched, truncated}; --text prints file:line text",
			Guardrails: []string{"the logs hold other sessions' screen excerpts: quote no more of them than the user asked about", "every text is redacted, its control characters shown as escapes, and cut at 4 KiB", "read-only on the state directory"},
			Examples:   []string{"corex logs show watchdog.log --since 2h", "corex logs show --handle claude-02 --grep error --tail 50 --text"},
			Run:        logsShow,
		},
		{
			Path: path("logs", "export"), Summary: "write a .tar.gz debug bundle: the selected logs redacted, and manifest.json",
			Args: []cli.Arg{rest("name", cli.KindSingleLine, false, "log files by name (default: every file)")},
			Flags: []cli.Flag{
				req(f("out", cli.KindPath, "the bundle to create, outside the state directory; it must not exist")),
				f("since", cli.KindSingleLine, "only lines since a duration ago (2h, 3d) or an RFC 3339 time"),
				f("handle", cli.KindHandle, "only the waker log <H>.log and JSON lines whose handle is H"),
			},
			Tier: cli.TierUndoable, Mutating: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator, RefusalWritesNoState: true,
			Result:     "{out, written, files: [{name, size, source_size, mtime, sha256}], bytes}; the manifest holds the corex version, created_at, the state dir (home as ~), and those files",
			Guardrails: []string{"an --out inside the state directory is failed_precondition, an existing one conflict (exit 5)", "writes only --out (0600): nothing under the state directory"},
			Examples:   []string{"corex logs export --out ~/corex-logs.tar.gz", "corex logs export watchdog.log --since 1d --out /tmp/wd.tar.gz --dry-run"},
			Run:        logsExport,
		},
		// install
		{
			Path: path("install", "setup"), Summary: "install the skill, hooks, and harness settings for every found harness (or --agent), migrate the state directory in place, and bring its wakers to their leases",
			Flags: []cli.Flag{rep(enum("agent", harnesses, "only this harness (repeatable)")), b("force", "replace what setup did not install")},
			Tier:  cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:     "{binary, items, notes}",
			Guardrails: []string{"refused (exit 5, failed_precondition, changing nothing) over a state directory a later corex stamped or whose stamp does not decode"},
			Examples:   []string{"corex install setup --dry-run", "corex install setup --agent codex"},
			Run:        installSetup,
		},
		{
			Path: path("install", "status"), Summary: "what is installed, per harness, Codex hooks awaiting approval, and the runtime checks (rex, amq, state, trust, config)",
			Flags: []cli.Flag{rep(enum("agent", harnesses, "only this harness (repeatable)"))},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{binary, items, codex_hooks, checks}",
			Examples: []string{"corex install status", "corex install status --agent codex --text"},
			Run:      installStatus,
		},
		{
			Path: path("install", "remove"), Summary: "remove what setup installed",
			Flags: []cli.Flag{rep(enum("agent", harnesses, "only this harness (repeatable)")), b("force", "also remove what setup did not install")},
			Tier:  cli.TierUser, Mutating: true, Idempotent: true, DryRun: true, Audience: cli.AudienceAgent, Roles: []string{"operator"}, Guard: cli.GuardOperator,
			Result:   "{binary, items, notes}",
			Examples: []string{"corex install remove --dry-run", "corex install remove --agent pi"},
			Run:      installRemove,
		},
		// skill
		{
			Path: path("skill", "list"), Summary: "the agent guide's topics",
			Tier: cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{items: [{topic, summary, bytes}]}",
			Examples: []string{"corex skill list", "corex skill list --text"},
			Run:      skillList,
		},
		{
			Path: path("skill", "show"), Summary: "one topic of the agent guide",
			Args: []cli.Arg{a("topic", cli.KindTopic, false, "the topic (default: the index of topics)")},
			Tier: cli.TierRead, Audience: cli.AudienceAgent, Doc: true,
			Result:   "{topic, markdown}; without a topic, the index; --text prints the markdown; an unknown topic exits 4 naming the topics",
			Examples: []string{"corex skill show session --text", "corex skill show"},
			Run:      skillShow,
		},
		// top level
		{
			Path: path("acp"), Summary: "serve corex as an Agent Client Protocol (ACP) v2 agent on stdin and stdout: a session is one Epic",
			Flags: []cli.Flag{b("dangerously-skip-permissions", "take whoever started this command as the user: it may then open, prompt, answer, stop, and close the Epics this command opened. An Epic's agent, a consultant, a fenced launch, and a nested agent are still refused, and no amendment is approved")},
			Tier:  cli.TierLaunch, Mutating: true, Audience: cli.AudienceHuman, Stream: true,
			Result: "ACP v2 messages as NDJSON, and nothing else, on stdout; 0 once the client closes stdin, 130/143 on SIGINT/SIGTERM",
			Guardrails: []string{
				"an ACP client starts it; it is no command to run by hand",
				"without the flag the caller is judged as epic open judges it, once, when the command starts; a refused caller still gets an answer to initialize, and the refusal to every session method",
				"closing stdin, a lost client, or a signal stops no agent: session/resume picks the session up again; session/cancel stops the work and session/close closes the Epic",
			},
			Examples: []string{"corex acp", "corex acp --dangerously-skip-permissions"},
			Run:      acpServe,
		},
		{
			Path: path("schema"), Summary: "describe the commands for a program: what there is, one group, one command, or the error codes; offline",
			Args:  []cli.Arg{rest("command", cli.KindCommand, false, "a group's or a command's words, or errors (default: an index)")},
			Flags: []cli.Flag{b("all", "every command and error code at once (over 100 KB)")},
			Tier:  cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "the index {envelope, groups: [{name, summary, verbs}], commands, more}; a group {name, summary, verbs, commands}; a command's entry; {errors}; with --all {envelope, groups, commands, errors}",
			Examples: []string{"corex schema mail", "corex schema agent summon", "corex schema errors"},
			Run:      schemaCmd,
		},
		{
			Path: path("help"), Summary: "the help of a noun or a command: corex help <noun> [verb] is corex <noun> [verb] --help",
			Args: []cli.Arg{rest("command", cli.KindCommand, false, "a noun's or a command's words (default: every noun)")},
			Tier: cli.TierRead, Audience: cli.AudienceHuman,
			Result:   "{command, help}, as --help; --text prints the page; words that name nothing exit 2 with suggestions",
			Examples: []string{"corex help epic", "corex help agent summon"},
			Run:      helpCmd,
		},
		{
			Path: path("completion"), Summary: "print a shell completion script for every noun, verb, flag, and enum value",
			Args: []cli.Arg{{Name: "shell", Required: true, Value: cli.Value{Kind: cli.KindEnum, Enum: cli.Shells}, Help: "bash, zsh, or fish"}},
			Tier: cli.TierRead, Audience: cli.AudienceHuman,
			Result:     "the script itself on stdout, in every mode",
			Guardrails: []string{"a shell protocol: the script on stdout whatever the mode, never an envelope; it changes nothing until your shell loads it"},
			Examples:   []string{`source <(corex completion bash)`, `corex completion zsh > "${fpath[1]}/_corex"`, "corex completion fish > ~/.config/fish/completions/corex.fish"},
			Run:        completionCmd,
		},
		{
			Path: path("version"), Summary: "the corex version (also corex --version, -V)",
			Tier: cli.TierRead, Audience: cli.AudienceAgent,
			Result:   "{version}",
			Examples: []string{"corex version", "corex --version"},
			Run:      versionCmd,
		},
	}
}
