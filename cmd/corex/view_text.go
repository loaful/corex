package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// Bounds of the text views: a body prints its first bodyLines lines, each
// cut to bodyWidth runes, and epic show its viewMail newest messages. What
// they leave out is counted, beside the command that prints it whole.
const (
	bodyLines = 20
	bodyWidth = 400
	viewMail  = 10
)

// when is t in the reader's own time, to the minute; "-" for none.
func when(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("01-02 15:04")
}

// body prints an agent's text under pad, its lines and their indentation
// kept, no control in it reaching the terminal; when a bound left some of it
// out, a last line says what, and all is the command that prints it whole.
func body(w io.Writer, pad, text, all string) {
	lines := strings.Split(strings.Trim(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	var left []string
	if n := len(lines) - bodyLines; n > 0 {
		lines, left = lines[:bodyLines], append(left, fmt.Sprintf("%d more line(s)", n))
	}
	cut := 0
	for _, ln := range lines {
		ln = out.Visible(strings.ReplaceAll(ln, "\t", "    "))
		if utf8.RuneCountInString(ln) > bodyWidth {
			ln, cut = string([]rune(ln)[:bodyWidth])+"…", cut+1
		}
		fmt.Fprintln(w, strings.TrimRight(pad+ln, " "))
	}
	if cut > 0 {
		left = append(left, fmt.Sprintf("%d long line(s) cut", cut))
	}
	if len(left) > 0 {
		more(w, pad, strings.Join(left, ", "), all)
	}
}

// more says what a view left out, and the command that shows it.
func more(w io.Writer, pad, left, cmd string) { fmt.Fprintf(w, "%s… %s: %s\n", pad, left, cmd) }

// table prints rows under a title and a header, each cell already clean.
func table(w io.Writer, title, header string, rows []string) error {
	fmt.Fprintf(w, "\n%s:\n", title)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  "+header)
	for _, r := range rows {
		fmt.Fprintln(tw, "  "+r)
	}
	return tw.Flush()
}

func row(cells ...string) string { return strings.Join(cells, "\t") }

// sessionText is epic show for a person: what the Epic is and how far, the
// lead's narrative, its Slices, who is in it, what is owed, its newest mail,
// what the view does not cover, and last the hand-back's first lines. The
// JSON and --fields keep every field and value. hub and personal are the
// --hub and --personal it was read with: the commands it names need them too.
func sessionText(v app.SessionView, hub, personal string) func(io.Writer) error {
	return func(w io.Writer) error {
		show := "corex epic show " + cell(v.Session.SessionID, 64)
		if hub != "" {
			show += " --hub " + quoted(hub)
		}
		if personal != "" {
			show += " --personal " + quoted(personal)
		}
		name, state, dir := v.Session.Epic, "", ""
		if lc := v.Lifecycle; lc != nil {
			state, dir = lc.State, lc.Dir
			if name == "" {
				name = lc.Name
			}
		}
		fmt.Fprintf(w, "%s  %s  %s\n", cell(name, 80), cell(v.Session.SessionID, 64), stateText(state, v.Stopped))
		if dir != "" {
			fmt.Fprintf(w, "dir: %s\n", whole(dir))
		}
		if v.GoalPath != "" {
			fmt.Fprintf(w, "goal: %s\n", whole(v.GoalPath))
		}
		if v.GrantPath != "" {
			fmt.Fprintf(w, "grant: %s (r%d)\n", whole(v.GrantPath), max(v.GrantRevision, 1))
		}
		fmt.Fprintf(w, "as of: %s\n", when(v.AsOf.At))
		if n := v.Narrative; n != nil {
			fmt.Fprintf(w, "\nNarrative (%s):\n", when(n.At))
			body(w, "  ", n.Text, show+" --fields narrative")
		}
		if err := slicesText(w, v.Progress, v.Observed); err != nil {
			return err
		}
		if err := membersText(w, v.Members); err != nil {
			return err
		}
		if err := obligationsText(w, v.Obligations); err != nil {
			return err
		}
		if err := mailText(w, v.Activity, show); err != nil {
			return err
		}
		if len(v.CoverageGaps) > 0 {
			fmt.Fprint(w, "\nNot covered:\n")
			for _, g := range v.CoverageGaps {
				fmt.Fprintf(w, "  %s: %s", cell(g.Kind, 40), cell(g.Note, 160))
				if n := len(g.Refs); n > 0 {
					fmt.Fprintf(w, " (%d message(s))", n)
				}
				fmt.Fprintln(w)
			}
		}
		if h := v.HandBack; h != nil {
			fmt.Fprintf(w, "\nHand-back #%d (%s, by %s, grant r%d):\n  digest: %s\n", h.Seq, when(h.At), cell(string(h.By), 40), h.DeclaredRevision(), cell(h.Digest, 80))
			if n := len(h.Artifacts); n > 0 {
				fmt.Fprintf(w, "  artifacts: %d (corex epic artifacts %s)\n", n, cell(v.Session.SessionID, 64))
			}
			fmt.Fprintln(w)
			body(w, "  ", h.Body, show+" --fields hand_back")
		}
		return nil
	}
}

// slicesText is the lead's record p of its Slices, and beside each that corex
// saw further on (o) how far, and by what.
func slicesText(w io.Writer, p *store.EpicProgress, o *store.ObservedProgress) error {
	if p == nil || len(p.Slices) == 0 {
		return nil
	}
	title := fmt.Sprintf("Slices, %d of %d done", p.DoneSlices, p.TotalSlices)
	if p.Percent != nil {
		title += fmt.Sprintf(" (%d%%)", *p.Percent)
	}
	if !p.PlanComplete {
		title += ", plan not complete"
	}
	if !o.Raised() || len(o.Slices) != len(p.Slices) {
		var rows []string
		for _, s := range p.Slices {
			rows = append(rows, row(cell(s.ID, 20), cell(string(s.Stage), 20), cell(s.Title, 80), cell(s.Note, 80)))
		}
		return table(w, title, "ID\tSTAGE\tTITLE\tNOTE", rows)
	}
	title += ", as the lead recorded " + when(p.UpdatedAt) + "; corex sees more since"
	if o.Percent != nil {
		title += fmt.Sprintf(" (%d%%)", *o.Percent)
	}
	var rows []string
	for i, s := range p.Slices {
		seen := "-"
		if by := o.Slices[i].Evidence; by != nil {
			ref := by.Ref
			if by.Kind == store.EvidenceCommit {
				ref = ref[:min(len(ref), 12)]
			}
			seen = fmt.Sprintf("%s, by %s %s", o.Slices[i].Stage, strings.ReplaceAll(string(by.Kind), "_", " "), cell(ref, 60))
		}
		rows = append(rows, row(cell(s.ID, 20), cell(string(s.Stage), 20), seen, cell(s.Title, 80), cell(s.Note, 80)))
	}
	return table(w, title, "ID\tSTAGE\tCOREX SEES\tTITLE\tNOTE", rows)
}

func membersText(w io.Writer, members []app.ViewMember) error {
	if len(members) == 0 {
		return nil
	}
	var rows []string
	for _, m := range members {
		state := "live"
		if !m.Live {
			state = "departed"
			if m.DepartReason != "" {
				state += " (" + cell(m.DepartReason, 40) + ")"
			}
		}
		if len(m.Attention) > 0 {
			state += ", needs attention: " + cell(strings.Join(m.Attention, ", "), 80)
		}
		rows = append(rows, row(cell(string(m.Handle), 40), cell(m.Role, 20), cell(string(m.Kind), 10), state, cell(m.Task, 60)))
	}
	return table(w, "Members", "HANDLE\tROLE\tKIND\tSTATE\tTASK", rows)
}

func obligationsText(w io.Writer, open []app.ViewObligation) error {
	if len(open) == 0 {
		_, err := fmt.Fprintln(w, "\nOpen obligations: none")
		return err
	}
	var rows []string
	for _, o := range open {
		rows = append(rows, row(cell(o.OwedBy, 40), cell(o.OwedTo, 40), cell(o.Kind, 20), (time.Duration(o.AgeSeconds)*time.Second).String(), cell(o.Subject, 60), cell(o.Ref, 80)))
	}
	return table(w, "Open obligations", "OWED BY\tOWED TO\tKIND\tAGE\tSUBJECT\tMESSAGE", rows)
}

// mailText lists the newest of the view's messages (newest first in it).
func mailText(w io.Writer, mail []app.ViewMessage, show string) error {
	if len(mail) == 0 {
		return nil
	}
	var rows []string
	for _, m := range mail[:min(viewMail, len(mail))] {
		rows = append(rows, row(when(m.Created), cell(m.From, 40), cell(strings.Join(m.To, ","), 40), cell(m.Kind, 20), cell(m.Subject, 60), cell(m.Ref, 80)))
	}
	if err := table(w, "Recent mail", "AT\tFROM\tTO\tKIND\tSUBJECT\tMESSAGE", rows); err != nil {
		return err
	}
	if n := len(mail) - len(rows); n > 0 {
		more(w, "  ", fmt.Sprintf("%d more message(s)", n), show+" --fields activity")
	}
	return nil
}

// inboxText is hub inbox for a person: a block per entry (its number, time,
// kind, Epic, and author, then its subject and the first lines of its body),
// then the inbox it is of and the --since that reads on.
func inboxText(p app.HubInboxPage) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(p.Items) == 0 {
			fmt.Fprintln(w, "No items.")
		}
		for i, e := range p.Items {
			if i > 0 {
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "#%d  %s  %s", e.Seq, when(e.At), inboxKind(e))
			switch { // a notice is of no Epic and by no agent
			case e.Epic != "":
				fmt.Fprintf(w, "  %s  by %s", cell(e.Epic, 64), cell(string(e.By), 40))
			case e.Kind == store.InboxMessage:
				fmt.Fprintf(w, "  %s  by %s", messageTo(e), cell(string(e.By), 40))
				if e.FromProject != "" {
					fmt.Fprintf(w, " of the project %s", cell(e.FromProject, 80))
				}
			}
			fmt.Fprintln(w)
			if e.Subject != "" {
				fmt.Fprintf(w, "  subject: %s\n", cell(e.Subject, 160))
			}
			if strings.TrimSpace(e.Body) != "" {
				// The entry itself, by its number: the Epic's own view holds
				// its latest hand-back, which may be another one.
				body(w, "  ", e.Body, fmt.Sprintf("corex hub inbox --hub %s --since %d --limit 1 --json", quoted(p.Hub), e.Seq-1))
			}
			if e.Asked != "" {
				fmt.Fprintln(w, "  the user's words:")
				body(w, "  ", e.Asked, fmt.Sprintf("corex hub inbox --hub %s --since %d --limit 1 --json", quoted(p.Hub), e.Seq-1))
			}
		}
		fmt.Fprintf(w, "\nhub: %s\nstore: %s\n\n", whole(p.Hub), cell(p.StoreID, 80))
		if f := out.ListFooter(len(p.Items), -1, p.Truncated, ""); f != "" {
			fmt.Fprint(w, f+"; ")
		}
		_, err := fmt.Fprintf(w, "next since: %d\n", p.NextSince)
		return err
	}
}

// unownedText lists the Epics that wait with no live owner.
func unownedText(items []app.UnownedEpic) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(items) == 0 {
			_, err := fmt.Fprintln(w, "No Epic waits without a live owner.")
			return err
		}
		for _, u := range items {
			fmt.Fprintf(w, "%s  %s", cell(u.SessionID, 64), cell(u.Name, 80))
			if u.Project != "" {
				fmt.Fprintf(w, "  of the project %s, which nobody holds", cell(u.Project, 80))
			}
			if u.LastOwner != "" {
				fmt.Fprintf(w, "  last owned by %s", cell(string(u.LastOwner), 40))
			}
			fmt.Fprintln(w)
			for _, x := range u.Waits {
				fmt.Fprintf(w, "  #%d  %s  %s %s\n", x.Seq, when(x.At), cell(x.Kind, 20), cell(x.Subject, 80))
			}
		}
		_, err := fmt.Fprintln(w, "\ntake one: corex hub take <session_id>")
		return err
	}
}

// takenText is an Epic as its new owner reads it.
func takenText(r app.TakeResult) func(io.Writer) error {
	return func(w io.Writer) error {
		verb := "owns"
		switch {
		case r.Changed && r.DryRun:
			verb = "would take over"
		case r.Changed:
			verb = "took over"
		}
		fmt.Fprintf(w, "%s %s %s  %s\n", cell(string(r.Owner), 40), verb, cell(r.SessionID, 64), cell(r.Name, 80))
		if r.Project != "" {
			fmt.Fprintf(w, "for the project: %s\n", cell(r.Project, 80))
		}
		if r.LastProject != "" && r.Changed {
			fmt.Fprintf(w, "from the project: %s\n", cell(r.LastProject, 80))
		}
		if r.TakenFrom != "" {
			fmt.Fprintf(w, "taken from: %s, which is live", cell(string(r.TakenFrom), 40))
			if r.Told != nil {
				fmt.Fprintf(w, " (told: %t)", *r.Told)
			}
			fmt.Fprintln(w)
		}
		if c := r.Contract; c != nil {
			fmt.Fprintf(w, "contract r%d: ", c.Revision)
			if c.Path != nil {
				fmt.Fprintf(w, "%s (unchanged: %t)\n", whole(*c.Path), c.SHA256OK)
			} else {
				fmt.Fprintln(w, "the user's words alone")
			}
			body(w, "  ", c.Words, "corex epic grant "+r.SessionID)
		}
		for _, q := range r.Questions {
			fmt.Fprintf(w, "\nopen question #%d by %s\n", q.Seq, cell(string(q.By), 40))
			body(w, "  ", q.Question, "corex hub reply "+strconv.FormatInt(q.Seq, 10)+" --body <answer>")
		}
		for _, a := range r.Amendments {
			fmt.Fprintf(w, "\nproposed amendment %s by %s\n", cell(a.AmID, 20), cell(string(a.ProposedBy), 40))
			body(w, "  ", a.Words, "corex epic amend show "+a.AmID)
		}
		if h := r.HandBack; h != nil {
			fmt.Fprintf(w, "\nhand-back #%d by %s, %s\n", h.Seq, cell(string(h.By), 40), when(h.At))
			body(w, "  ", h.Body, "corex epic show "+r.SessionID+" --fields hand_back --json")
			return nil
		}
		_, err := fmt.Fprintln(w, "\nno hand-back yet")
		return err
	}
}

// messageTo is who the message e is for.
func messageTo(e app.InboxEntry) string {
	switch {
	case e.Project != "":
		return "to the project " + cell(e.Project, 80)
	case e.To != "":
		return "to " + cell(string(e.To), 40)
	}
	return "to the user"
}

// inboxKind is e's kind and what it is of: the hand-back's number, the
// amendment and its state, the entry it answers.
func inboxKind(e app.InboxEntry) string {
	kind := cell(e.Kind, 20)
	switch {
	case e.Kind == store.InboxHandBack && e.HandBackSeq > 0:
		kind += fmt.Sprintf(" #%d", e.HandBackSeq)
	case e.AmendID != "":
		kind += " " + cell(e.AmendID, 20) + " " + cell(e.AmendState, 20)
	}
	if e.GrantRevision > 0 {
		kind += fmt.Sprintf(" (r%d)", e.GrantRevision)
	}
	if e.InReplyTo > 0 {
		kind += fmt.Sprintf(" (answers #%d)", e.InReplyTo)
	}
	return kind
}

// amendsText is epic amend list for a person: a block per amendment, what
// it would change, and the command that shows its diff.
func amendsText(items []app.AmendView) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(items) == 0 {
			_, err := fmt.Fprintln(w, "No items.")
			return err
		}
		for i, a := range items {
			if i > 0 {
				fmt.Fprintln(w)
			}
			state := cell(a.State, 20)
			if a.Revision > 0 {
				state += fmt.Sprintf(" as r%d", a.Revision)
			}
			if a.StateAt != nil {
				state += " " + when(*a.StateAt)
			}
			if a.Reason != "" {
				state += " (" + cell(a.Reason, 80) + ")"
			}
			fmt.Fprintf(w, "%s  %s  %s\n", cell(a.AmID, 20), cell(a.SessionID, 64), state)
			if !a.Intact {
				fmt.Fprintln(w, "  NOT INTACT: its record no longer matches its digest")
			}
			fmt.Fprintf(w, "  proposed: %s by %s, on r%d\n", when(a.ProposedAt), cell(string(a.ProposedBy), 40), a.BaseRevision)
			if a.ContractSHA256 != nil {
				from := "stdin"
				if a.SourceGoalPath != nil {
					from = whole(*a.SourceGoalPath)
				}
				fmt.Fprintf(w, "  new contract: %s\n", from)
			}
			for _, r := range a.Releases {
				fmt.Fprintf(w, "  releases: %s = %s\n", whole(r.Item), whole(r.Target))
			}
			show := "corex epic amend show " + cell(a.AmID, 20) + " --hub " + quoted(a.HubDir)
			if strings.TrimSpace(a.Words) != "" {
				fmt.Fprintln(w, "  words:")
				body(w, "    ", a.Words, show)
			}
			fmt.Fprintf(w, "  diff: %s\n", show)
		}
		return nil
	}
}

// quoted is s as one shell word on one inert line.
func quoted(s string) string { return whole(shellWord(s)) }
