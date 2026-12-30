package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/blob"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

// The mail verbs run amq as the caller through the gateway
// (app.Env.ManagedMail), always with --json, and return what amq printed
// as data: bodies capped, list views bounded and reduced to snippets.

// mailbox is the caller's Env, location, and a way to run one managed verb.
type mailbox struct {
	env app.Env
	loc app.Location
	c   *cli.Ctx
}

func openMailbox(c *cli.Ctx) (mailbox, error) {
	env, loc, err := caller(c)
	if err != nil {
		return mailbox{}, err
	}
	return mailbox{env: env, loc: loc, c: c}, nil
}

// run runs managed verb with args and decodes amq's JSON output into v.
func (m mailbox) run(verb string, args []string, v any) error {
	return m.runIn(verb, args, "", v)
}

// runIn is run with stdin: a resolved body travels there, under --body -,
// so no layer below reads its text as @FILE or - again.
func (m mailbox) runIn(verb string, args []string, stdin string, v any) error {
	ctx, cancel := within(m.c, 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, err := m.env.ManagedMail(ctx, m.loc, verb, args, strings.NewReader(stdin), &stdout, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if code == 3 {
			return fault.New(fault.NotFound, "amq %s: %s", verb, msg).With("kind", "message")
		}
		return fault.New(fault.Internal, "amq %s exited %d: %s", verb, code, msg)
	}
	if v == nil {
		return nil
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 {
		raw = []byte("null")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fault.New(fault.Internal, "decode amq %s: %v", verb, err)
	}
	return nil
}

// runPartial runs a managed verb whose stdout may already hold a committed
// JSON prefix when an error happens part way through (such as mail drain).
// It decodes stdout into v even on error, reporting whether stdout decoded.
func (m mailbox) runPartial(verb string, args []string, v any) (bool, error) {
	ctx, cancel := within(m.c, 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, runErr := m.env.ManagedMail(ctx, m.loc, verb, args, strings.NewReader(""), &stdout, &stderr)
	var callErr error
	if runErr != nil {
		callErr = runErr
	} else if code != 0 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if code == 3 {
			callErr = fault.New(fault.NotFound, "amq %s: %s", verb, msg).With("kind", "message")
		} else {
			callErr = fault.New(fault.Internal, "amq %s exited %d: %s", verb, code, msg)
		}
	}
	if v == nil {
		return false, callErr
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 {
		return false, callErr
	}
	if err := json.Unmarshal(raw, v); err != nil {
		if callErr != nil {
			return false, callErr
		}
		return false, fault.New(fault.Internal, "decode amq %s: %v", verb, err)
	}
	return true, callErr
}

// capBody bounds obj[key] to max bytes, spilling the whole body to the
// blob cache, and records truncated, full_path, and total_bytes beside it.
func (m mailbox) capBody(obj map[string]any, key string, max int) error {
	body, ok := obj[key].(string)
	if !ok {
		return nil
	}
	capped, err := blob.Cap(m.env.Paths.Blobs(), body, max)
	if err != nil {
		return err
	}
	obj[key], obj["truncated"], obj["total_bytes"] = capped.Body, capped.Truncated, capped.TotalBytes
	if capped.FullPath != "" {
		obj["full_path"] = capped.FullPath
	}
	return nil
}

// postArgs are a send's or reply's flags; the body goes on stdin (runIn).
func postArgs(in cli.Input) []string {
	var args []string
	for _, k := range []string{"subject", "kind", "priority", "notify", "labels", "follow-up", "news-within", "reminder-notify", "thread", "refs", "control", "op-id"} {
		if v := in.Str(k); v != "" {
			args = append(args, "--"+k, v)
		}
	}
	return append(args, "--body=-", "--json")
}

func validatePostFlags(in cli.Input) error {
	if in.Str("priority") == "urgent" && in.Str("notify") == "passive" {
		return fault.New(fault.Usage, "--priority urgent cannot be combined with --notify passive")
	}
	if in.Str("reminder-notify") != "" && in.Str("follow-up") == "" && in.Str("news-within") == "" {
		return fault.New(fault.Usage, "--reminder-notify needs --follow-up or --news-within")
	}
	return nil
}

// answerComes stands beside what an agent sent that asks for an answer, and
// beside a mailbox with nothing new: the two places it would poll from.
const answerComes = "an answer arrives as a notice after you end your turn: do not wait or look for it in this one"

// awaited adds the note to what was sent when a message of kind asks for an
// answer.
func awaited(sent map[string]any, kind string) map[string]any {
	if core.RequestKinds[kind] {
		return withNote(sent)
	}
	return sent
}

func withNote(data map[string]any) map[string]any {
	data["note"] = answerComes
	return data
}

func mailSend(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if err := validatePostFlags(in); err != nil {
		return cli.Result{}, err
	}
	var to []core.Handle
	for _, h := range strings.Split(in.Str("to"), ",") {
		if !slices.Contains(to, core.Handle(h)) {
			to = append(to, core.Handle(h))
		}
	}
	// amq refuses several recipients on its default p2p thread, and the
	// adapter never invents a thread name, so say so before anything runs.
	if len(to) > 1 && in.Str("thread") == "" {
		return cli.Result{}, fault.New(fault.Usage, "--to names %d recipients, and a send to several needs --thread <name> (one thread they all share)", len(to))
	}
	hasReminder := in.Str("follow-up") != "" || in.Str("news-within") != ""
	if hasReminder && len(to) != 1 {
		return cli.Result{}, fault.New(fault.Usage, "--follow-up and --news-within require exactly one recipient (got %d)", len(to))
	}
	body, err := cli.ReadBody(in.Str("body"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	if in.DryRun() {
		p, err := m.env.PreviewPostWithOptions(m.loc, app.PostPreviewOptions{
			To: to, Kind: in.Str("kind"), Priority: in.Str("priority"), Notify: in.Str("notify"), HasReminder: hasReminder,
		})
		return cli.Result{Data: map[string]any{"dry_run": true, "would": p, "subject": in.Str("subject"), "body_bytes": len(body)}}, err
	}
	var sent map[string]any
	names := make([]string, len(to))
	for i, h := range to {
		names[i] = string(h)
	}
	if err := m.runIn("send", append([]string{"--to", strings.Join(names, ",")}, postArgs(in)...), body, &sent); err != nil {
		return cli.Result{}, err
	}
	if sent["id"] == nil && sent["inbox_seq"] != nil {
		return cli.Result{Data: sent, Human: line(fmt.Sprintf("Kept in the Hub's inbox as #%v (routed to %v)", sent["inbox_seq"], sent["routed_to"]))}, nil
	}
	return cli.Result{Data: awaited(sent, in.Str("kind")), Human: line(fmt.Sprintf("Sent %v to %v", sent["id"], sent["to"]))}, nil
}

func mailReply(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if err := validatePostFlags(in); err != nil {
		return cli.Result{}, err
	}
	hasReminder := in.Str("follow-up") != "" || in.Str("news-within") != ""
	body, err := cli.ReadBody(in.Str("body"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	if in.DryRun() {
		p, err := m.env.PreviewPostWithOptions(m.loc, app.PostPreviewOptions{
			ReplyTo: in.Arg("id"), Kind: in.Str("kind"), Priority: in.Str("priority"), Notify: in.Str("notify"), Labels: amq.ParseLabels(in.Str("labels")), HasReminder: hasReminder, Body: body,
		})
		return cli.Result{Data: map[string]any{"dry_run": true, "would": p, "body_bytes": len(body)}}, err
	}
	var sent map[string]any
	if err := m.runIn("reply", append([]string{"--id", in.Arg("id")}, postArgs(in)...), body, &sent); err != nil {
		return cli.Result{}, err
	}
	if sent["inbox_seq"] != nil {
		return cli.Result{Data: sent, Human: line(fmt.Sprintf("Kept in the Hub's inbox as #%v, the answer to #%v", sent["inbox_seq"], sent["in_reply_to"]))}, nil
	}
	return cli.Result{Data: awaited(sent, in.Str("kind")), Human: line(fmt.Sprintf("Replied %v to %v", sent["id"], sent["to"]))}, nil
}

// mailRead reads messages where they are, unread ones too: the caller's own, and for the live
// lead of an Epic those of its session (app.Env.ReadSessionMessages).
func mailRead(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	items, missing := []map[string]any{}, []map[string]any{}
	for _, id := range in.Args["id"] {
		it, reason, err := m.message(id)
		if err != nil {
			return cli.Result{}, err
		}
		if it == nil {
			missing = append(missing, map[string]any{"id": id, "reason": reason})
			continue
		}
		if err := m.capBody(it, "body", in.Int("max-body-bytes")); err != nil {
			return cli.Result{}, err
		}
		items = append(items, it)
	}
	data := map[string]any{"items": items, "total": len(items), "truncated": false}
	var gone error
	if len(missing) > 0 {
		data["missing"] = missing
		gone = fault.New(fault.NotFound, "no message %v: %v", missing[0]["id"], missing[0]["reason"]).With("kind", "message")
	}
	return cli.Result{Data: data, Human: drainedText(items), Incomplete: gone != nil && len(items) > 0}, gone
}

// message is message id as mail drain gives it, read where it is; nil and why
// when the caller has none such to read.
func (m mailbox) message(id string) (map[string]any, string, error) {
	var msg struct {
		Header map[string]any `json:"header"`
		Body   string         `json:"body"`
	}
	err := m.run("read", []string{"--id", id, "--json"}, &msg)
	if err == nil && msg.Header != nil {
		msg.Header["body"] = msg.Body
		return msg.Header, "", nil
	}
	if f, ok := fault.As(err); err != nil && (!ok || f.Code != fault.NotFound) {
		return nil, "", err
	}
	const none = "it is not in your mailbox"
	ctx, cancel := within(m.c, time.Minute)
	defer cancel()
	read, err := m.env.ReadSessionMessages(ctx, m.loc, []string{id})
	if err != nil {
		return nil, none, nil // no lead: its own mailbox is all it reads
	}
	if len(read.Messages) == 0 {
		if len(read.CoverageGaps) > 0 {
			return nil, read.CoverageGaps[0].Note, nil
		}
		return nil, none, nil
	}
	v := read.Messages[0]
	return map[string]any{"id": v.Ref, "from": v.From, "to": v.To, "thread": v.Thread, "subject": v.Subject, "created": v.Created, "kind": v.Kind, "priority": v.Priority, "body": v.Body}, "", nil
}

func mailDrain(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	forTurn := in.Bool("for-turn")
	args := []string{"--limit", strconv.Itoa(in.Int("limit")), "--json", "--include-body"}
	if forTurn {
		args = append(args, "--for-turn")
	}
	var res struct {
		Drained   []map[string]any   `json:"drained"`
		Passive   []map[string]any   `json:"passive"`
		Count     int                `json:"count"`
		Remaining app.DrainRemaining `json:"remaining"`
	}
	hasData, callErr := m.runPartial("drain", args, &res)
	if callErr != nil && (!hasData || (!forTurn && len(res.Drained) == 0)) {
		return cli.Result{}, callErr
	}
	if res.Drained == nil {
		res.Drained = []map[string]any{}
	}
	for _, it := range res.Drained {
		if err := m.capBody(it, "body", in.Int("max-body-bytes")); err != nil {
			if callErr != nil {
				return cli.Result{}, callErr
			}
			return cli.Result{}, err
		}
	}
	m.showTask(slices.Concat(res.Passive, res.Drained)) // work that wakes stands before work that does not
	if forTurn {
		if res.Passive == nil {
			res.Passive = []map[string]any{}
		}
		remTotal := res.Remaining.Urgent + res.Remaining.Eligible + res.Remaining.Passive
		data := map[string]any{
			"items":     res.Drained,
			"passive":   res.Passive,
			"total":     len(res.Drained) + len(res.Passive),
			"truncated": remTotal > 0,
			"remaining": res.Remaining,
		}
		return cli.Result{Data: data, Human: drainedForTurnText(res.Drained, res.Passive, res.Remaining), Incomplete: callErr != nil}, callErr
	}
	data := map[string]any{"items": res.Drained, "total": len(res.Drained), "truncated": len(res.Drained) >= in.Int("limit")}
	if len(res.Drained) == 0 && callErr == nil {
		withNote(data)
	}
	return cli.Result{Data: data, Human: drainedText(res.Drained), Incomplete: callErr != nil}, callErr
}

func drainedForTurnText(drained, passive []map[string]any, rem app.DrainRemaining) func(io.Writer) error {
	return func(w io.Writer) error {
		total := len(drained) + len(passive)
		remTotal := rem.Urgent + rem.Eligible + rem.Passive
		if total == 0 && remTotal == 0 {
			fmt.Fprintln(w, "No unread messages.")
			return nil
		}
		field := func(it map[string]any, k string) string {
			if v, ok := it[k].(string); ok && v != "" {
				return out.Visible(v)
			}
			return "-"
		}
		if total > 0 {
			fmt.Fprintf(w, "[AMQ] %d new message(s):\n\n", total)
		}
		for _, it := range drained {
			fmt.Fprintf(w, "- From: %s\n  Thread: %s\n  ID: %s\n  Subject: %s\n  Priority: %s\n  Kind: %s\n  Created: %s\n",
				field(it, "from"), field(it, "thread"), field(it, "id"), field(it, "subject"), field(it, "priority"), field(it, "kind"), field(it, "created"))
			fmt.Fprintf(w, "  Body:\n%s\n", strings.TrimRight(field(it, "body"), "\n"))
			if it["truncated"] == true {
				fmt.Fprintf(w, "  [truncated: %s bytes in all; the whole body is in %s]\n", out.Visible(fmt.Sprint(it["total_bytes"])), out.Visible(fmt.Sprint(it["full_path"])))
			}
			fmt.Fprint(w, "\n---\n")
		}
		if len(passive) > 0 {
			fmt.Fprintf(w, "[AMQ] %d passive message(s), as a digest:\n\n", len(passive))
			for _, it := range passive {
				fmt.Fprintf(w, "- From: %s\n  Thread: %s\n  ID: %s\n  Subject: %s\n  Priority: %s\n  Kind: %s\n  Preview: %s\n  Read: %s\n---\n",
					field(it, "from"), field(it, "thread"), field(it, "id"), field(it, "subject"), field(it, "priority"), field(it, "kind"),
					field(it, "preview"), field(it, "read"))
			}
		}
		fmt.Fprintf(w, "[AMQ] Unread: %d urgent, %d other wake-eligible, %d passive.\n", rem.Urgent, rem.Eligible, rem.Passive)
		return nil
	}
}

// showTask puts the work a drain just took on the caller's pane, by the subject
// of the last todo or review_request in it. The mail is taken whatever comes of
// the label.
func (m mailbox) showTask(drained []map[string]any) {
	for _, it := range slices.Backward(drained) {
		subject, _ := it["subject"].(string)
		if kind := it["kind"]; kind != "todo" && kind != "review_request" || strings.TrimSpace(subject) == "" {
			continue
		}
		ctx, cancel := within(m.c, 10*time.Second)
		defer cancel()
		_, _ = m.env.SetTaskSubject(ctx, m.loc, subject, taskMax)
		return
	}
}

// taskMax bounds, in characters, the subject showTask puts on a pane.
const taskMax = 60

// drainedText renders drained mail as the doorbell's reader expects it.
func drainedText(drained []map[string]any) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(drained) == 0 {
			fmt.Fprintln(w, "No unread messages.")
			return nil
		}
		field := func(it map[string]any, k string) string {
			if v, ok := it[k].(string); ok && v != "" {
				return out.Visible(v)
			}
			return "-"
		}
		fmt.Fprintf(w, "[AMQ] %d new message(s):\n\n", len(drained))
		for _, it := range drained {
			fmt.Fprintf(w, "- From: %s\n  Thread: %s\n  ID: %s\n  Subject: %s\n  Priority: %s\n  Kind: %s\n  Created: %s\n",
				field(it, "from"), field(it, "thread"), field(it, "id"), field(it, "subject"), field(it, "priority"), field(it, "kind"), field(it, "created"))
			fmt.Fprintf(w, "  Body:\n%s\n", strings.TrimRight(field(it, "body"), "\n"))
			if it["truncated"] == true {
				fmt.Fprintf(w, "  [truncated: %s bytes in all; the whole body is in %s]\n", out.Visible(fmt.Sprint(it["total_bytes"])), out.Visible(fmt.Sprint(it["full_path"])))
			}
			fmt.Fprint(w, "\n---\n")
		}
		return nil
	}
}

func mailList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if in.Bool("new") && in.Bool("cur") {
		return cli.Result{}, cli.Usage(c.Cmd, "--new and --cur pick opposite boxes: give one, or neither for both")
	}
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	var filterArgs []string
	for _, k := range []string{"from", "kind"} {
		if v := in.Str(k); v != "" {
			filterArgs = append(filterArgs, "--"+k, v)
		}
	}
	var entries []map[string]any
	switch {
	case in.Bool("new"):
		if err := m.run("list", append([]string{"--new"}, filterArgs...), &entries); err != nil {
			return cli.Result{}, err
		}
		ensureMailBox(entries, "new")
	case in.Bool("cur"):
		if err := m.run("list", append([]string{"--cur"}, filterArgs...), &entries); err != nil {
			return cli.Result{}, err
		}
		ensureMailBox(entries, "cur")
	default:
		var unread, read []map[string]any
		if err := m.run("list", append([]string{"--new"}, filterArgs...), &unread); err != nil {
			return cli.Result{}, err
		}
		if err := m.run("list", append([]string{"--cur"}, filterArgs...), &read); err != nil {
			return cli.Result{}, err
		}
		entries = mergeMailListEntries(unread, read)
	}
	me := m.me()
	root := m.env.Paths.Root()
	items := make([]map[string]any, 0, len(entries))
	for _, en := range entries {
		id, _ := en["id"].(string)
		box := amq.BoxDrained
		if en["box"] == "new" {
			box = amq.BoxUnread
		}
		item := map[string]any{"snippet": ""}
		for _, k := range []string{"id", "from", "subject", "thread", "created", "box", "kind", "priority"} {
			if v, ok := en[k]; ok {
				item[k] = v
			}
		}
		if prefix, err := amq.BodyPrefix(root, me, box, id, 4096); err == nil {
			item["snippet"] = cli.Snippet(prefix, 200)
		} else if box == amq.BoxUnread {
			if prefix, err := amq.BodyPrefix(root, me, amq.BoxDrained, id, 4096); err == nil {
				item["snippet"] = cli.Snippet(prefix, 200)
			}
		}
		items = append(items, item)
	}
	scope := fmt.Sprintf("mail list|%s|new=%v|cur=%v|from=%s|kind=%s", me, in.Bool("new"), in.Bool("cur"), in.Str("from"), in.Str("kind"))
	page, err := cli.Page(items, in, scope)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page}, nil
}

func ensureMailBox(entries []map[string]any, box string) {
	for _, en := range entries {
		if s, _ := en["box"].(string); s == "" {
			en["box"] = box
		}
	}
}

// mergeMailListEntries combines unread ("new") and read ("cur") box listings
// without duplicate IDs in amq's chronological order (created, then id
// ascending). If a message moved from new to cur between the two listings, the
// cur entry wins because amq moves messages strictly one-way.
func mergeMailListEntries(unread, read []map[string]any) []map[string]any {
	ensureMailBox(unread, "new")
	ensureMailBox(read, "cur")
	merged := make([]map[string]any, 0, len(unread)+len(read))
	index := make(map[string]int, len(unread)+len(read))
	add := func(en map[string]any) {
		id, _ := en["id"].(string)
		if id != "" {
			if i, exists := index[id]; exists {
				merged[i] = en
				return
			}
			index[id] = len(merged)
		}
		merged = append(merged, en)
	}
	for _, en := range unread {
		add(en)
	}
	for _, en := range read {
		add(en)
	}
	slices.SortStableFunc(merged, compareMailListEntry)
	return merged
}

func compareMailListEntry(a, b map[string]any) int {
	ca, _ := a["created"].(string)
	cb, _ := b["created"].(string)
	ta, errA := time.Parse(time.RFC3339Nano, ca)
	tb, errB := time.Parse(time.RFC3339Nano, cb)
	switch {
	case errA == nil && errB == nil:
		if cmp := ta.Compare(tb); cmp != 0 {
			return cmp
		}
	case ca != cb:
		return strings.Compare(ca, cb)
	}
	ia, _ := a["id"].(string)
	ib, _ := b["id"].(string)
	return strings.Compare(ia, ib)
}

// me is the caller's handle, from its mailbox root's view.
func (m mailbox) me() string {
	se, err := m.env.ShellEnvOf(m.loc)
	if err != nil {
		return ""
	}
	return se.AMMe
}

func mailThread(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	args := []string{"--id", in.Arg("id"), "--limit", strconv.Itoa(in.Int("limit")), "--json", "--include-body"}
	var msgs []map[string]any
	if err := m.run("thread", args, &msgs); err != nil {
		return cli.Result{}, err
	}
	if msgs == nil {
		msgs = []map[string]any{}
	}
	for _, it := range msgs {
		if err := m.capBody(it, "body", in.Int("max-body-bytes")); err != nil {
			return cli.Result{}, err
		}
	}
	return cli.Result{Data: cli.List[map[string]any]{Items: msgs, Total: len(msgs), Truncated: len(msgs) >= in.Int("limit")}}, nil
}

func mailTrace(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	id := in.Arg("id")
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	args := []string{id, "--json"}
	if in.Bool("follow") {
		args = append(args, "--follow")
	}
	var doc any
	if err := m.run("trace", args, &doc); err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: map[string]any{"id": id, "trace": doc}}, nil
}

func mailDLQList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if in.Bool("new") && in.Bool("cur") {
		return cli.Result{}, cli.Usage(c.Cmd, "--new and --cur pick opposite boxes: give one, or neither for both")
	}
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	args := []string{"list", "--json"}
	for _, k := range []string{"new", "cur"} {
		if in.Bool(k) {
			args = append(args, "--"+k)
		}
	}
	var items []map[string]any
	if err := m.run("dlq", args, &items); err != nil {
		return cli.Result{}, err
	}
	page, err := cli.Page(items, in, fmt.Sprintf("mail dlq list|%s|new=%v|cur=%v", m.me(), in.Bool("new"), in.Bool("cur")))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page}, nil
}

func mailDLQRead(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	var doc map[string]any
	if err := m.run("dlq", []string{"read", "--id", in.Arg("id"), "--json"}, &doc); err != nil {
		return cli.Result{}, err
	}
	if doc != nil {
		if err := m.capBody(doc, "body", blob.DefaultMax); err != nil {
			return cli.Result{}, err
		}
	}
	return cli.Result{Data: doc, Human: dlqMessageText(doc)}, nil
}

// dlqMessageText renders a dead letter for a person: its failure metadata and
// message header lines, then its body, every control character made visible.
func dlqMessageText(doc map[string]any) func(io.Writer) error {
	return func(w io.Writer) error {
		if doc == nil {
			fmt.Fprintln(w, "No dead letter found.")
			return nil
		}
		printed := map[string]bool{
			"header": true, "body": true, "truncated": true, "total_bytes": true, "full_path": true,
		}
		for _, k := range []string{"id", "reason", "error", "attempts", "from", "to", "thread", "subject", "kind", "priority", "created", "failed_at", "box"} {
			if v, ok := doc[k]; ok {
				printed[k] = true
				fmt.Fprintf(w, "%s: %s\n", k, out.Visible(fmt.Sprint(v)))
			}
		}
		if h, ok := doc["header"].(map[string]any); ok {
			for _, k := range []string{"id", "from", "to", "thread", "subject", "kind", "priority", "created"} {
				if v, ok := h[k]; ok {
					fmt.Fprintf(w, "%s: %s\n", k, out.Visible(fmt.Sprint(v)))
				}
			}
		}
		var extra []string
		for k := range doc {
			if !printed[k] {
				extra = append(extra, k)
			}
		}
		slices.Sort(extra)
		for _, k := range extra {
			fmt.Fprintf(w, "%s: %s\n", out.Visible(k), out.Visible(fmt.Sprint(doc[k])))
		}
		if body, ok := doc["body"]; ok {
			fmt.Fprintf(w, "\n%s\n", out.Visible(fmt.Sprint(body)))
		}
		if doc["truncated"] == true {
			fmt.Fprintf(w, "[truncated: %s bytes in all; the whole body is in %s]\n", out.Visible(fmt.Sprint(doc["total_bytes"])), out.Visible(fmt.Sprint(doc["full_path"])))
		}
		return nil
	}
}

func mailDLQRetry(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if (in.Arg("id") == "") == !in.Bool("all") {
		return cli.Result{}, cli.Usage(c.Cmd, "name one dead letter, or every one with --all")
	}
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	if in.DryRun() {
		return dlqRetryPreview(m, in.Arg("id"), in.Bool("force"))
	}
	args := []string{"retry", "--json"}
	if id := in.Arg("id"); id != "" {
		args = append(args, "--id", id)
	}
	for _, k := range []string{"all", "force"} {
		if in.Bool(k) {
			args = append(args, "--"+k)
		}
	}
	var doc any
	if err := m.run("dlq", args, &doc); err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: map[string]any{"retried": doc}}, nil
}

// dlqRetryPreview is mail dlq retry --dry-run: the dead letters a retry
// would move back to the inbox, as amq lists them now (only id's, when one
// is named), and nothing moved. A named id the dead-letter queue lacks is
// not_found, as the retry would fail. Whether amq's max retries holds one
// back (without --force) amq decides as it retries; retry_count shows how
// many it had.
func dlqRetryPreview(m mailbox, id string, force bool) (cli.Result, error) {
	var items []map[string]any
	if err := m.run("dlq", []string{"list", "--json"}, &items); err != nil {
		return cli.Result{}, err
	}
	data, err := dlqRetryPlan(items, id, m.me(), force)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: data}, nil
}

// dlqMaxRetries is amq's limit on retries of one dead letter: a retry
// beyond it fails ("max retries (3) exceeded") unless --force.
const dlqMaxRetries = 3

// dlqRetryPlan is the preview of retrying id (every dead letter when "")
// among items, amq's dead-letter list for handle: would_retry the ones the
// retry moves back, held_back those past dlqMaxRetries it refuses without
// force.
func dlqRetryPlan(items []map[string]any, id, handle string, force bool) (map[string]any, error) {
	would, held := []map[string]any{}, []map[string]any{}
	for _, it := range items {
		if id != "" && it["id"] != id {
			continue
		}
		row := map[string]any{}
		for _, k := range []string{"id", "original_id", "failure_reason", "failure_time", "retry_count", "retry_state", "box"} {
			if v, ok := it[k]; ok {
				row[k] = v
			}
		}
		if n, ok := retryCount(it["retry_count"]); ok && n >= dlqMaxRetries && !force {
			row["reason"] = fmt.Sprintf("max retries (%d) reached: --force retries it", dlqMaxRetries)
			held = append(held, row)
			continue
		}
		would = append(would, row)
	}
	target := id
	if id == "" {
		target = "all"
	} else if len(would)+len(held) == 0 {
		return nil, fault.New(fault.NotFound, "no dead letter %s in %s's queue", id, handle).With("kind", "dead_letter").WithNext("corex mail dlq list")
	}
	return map[string]any{"dry_run": true, "would": "retry", "target": target, "handle": handle, "force": force, "would_retry": would, "held_back": held}, nil
}

// retryCount is a dead letter's retry_count as amq's JSON gives it.
func retryCount(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

// mailDLQPurge deletes dead letters, which nothing brings back: it needs
// the named confirmation --confirm purge, never -y, except to preview.
func mailDLQPurge(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if !in.DryRun() && in.Str("confirm") != "purge" {
		return cli.Result{}, fault.New(fault.ConfirmationRequired, "purging dead letters cannot be undone: confirm it with --confirm purge").
			WithHint("preview it first with --dry-run").WithNext("corex mail dlq purge --confirm purge")
	}
	m, err := openMailbox(c)
	if err != nil {
		return cli.Result{}, err
	}
	args := []string{"purge", "--json", "--yes"}
	if d := in.Str("older-than"); d != "" {
		args = append(args, "--older-than", d)
	}
	if in.DryRun() {
		args = append(args, "--dry-run")
	}
	var doc any
	if err := m.run("dlq", args, &doc); err != nil {
		return cli.Result{}, err
	}
	d := map[string]any{"purged": doc}
	if in.DryRun() {
		d = map[string]any{"dry_run": true, "would_purge": doc}
	}
	return cli.Result{Data: d}, nil
}
