package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// cell is a record's text as one table cell: one clean line of at most n
// runes (cli.Snippet), "-" when empty. Names and narratives are an agent's
// words, so nothing in them reaches the terminal as a control.
func cell(s string, n int) string {
	if s = cli.Snippet(s, n); s == "" {
		return "-"
	}
	return s
}

// whole is s as it is, every rune kept (spaces too), with each control,
// newline and tab included, escaped so it stays one inert line.
func whole(s string) string {
	if s == "" {
		return "-"
	}
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(out.Visible(s))
}

// stateText is an Epic's lifecycle state for a person, with a stop of its
// work that stands; a closed Epic is closed, stopped before or not.
func stateText(state string, stopped bool) string {
	s := cell(state, 20)
	if stopped && state != store.EpicClosed {
		s += " (stopped)"
	}
	return s
}

// text is epic list for a person: one row per Epic (its name, session,
// lifecycle, Slice progress as the lead recorded it and, when that is
// further, as corex sees it, latest hand-back, and the lead's narrative
// cut to a line), then the Epic worktrees not yet released. The JSON keeps
// every field; --fields picks others.
func (p epicPage) text(w io.Writer) error {
	if len(p.Items) == 0 {
		fmt.Fprintln(w, "No items.")
	} else {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSESSION\tSTATE\tPROGRESS\tHAND-BACK\tNARRATIVE")
		for _, e := range p.Items {
			state, progress, handBack, narrative := "", "-", "-", "-"
			if e.Lifecycle != nil {
				state = e.Lifecycle.State
			}
			if pr := e.Progress; pr != nil && pr.TotalSlices > 0 {
				progress = fmt.Sprintf("%d/%d", pr.DoneSlices, pr.TotalSlices)
				if pr.Percent != nil {
					progress += fmt.Sprintf(" (%d%%)", *pr.Percent)
				}
			}
			if o := e.Observed; o.Raised() && o.Percent != nil {
				progress += fmt.Sprintf(", corex sees %d%%", *o.Percent)
			} else if o.Raised() {
				progress += ", corex sees more"
			}
			if h := e.HandBack; h != nil {
				handBack = fmt.Sprintf("#%d %s", h.Seq, h.At.Local().Format("01-02 15:04"))
			}
			if e.Narrative != nil {
				narrative = cell(e.Narrative.Text, 60)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", cell(e.Name, 40), cell(e.SessionID, 64), stateText(state, e.Stopped), progress, handBack, narrative)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if len(p.Slots) > 0 {
		// A worktree's path and next action are what the operator copies
		// and runs: each prints whole, on a line of its own.
		fmt.Fprintln(w, "\nEpic worktrees not yet released:")
		for _, s := range p.Slots {
			fmt.Fprintf(w, "  %s  %s  %s\n", cell(s.State, 20), cell(s.Branch, 80), cell(s.SessionID, 64))
			fmt.Fprintf(w, "    path: %s\n", whole(s.Path))
			if s.Next != "" {
				fmt.Fprintf(w, "    next: %s\n", whole(s.Next))
			}
		}
	}
	if p.Hub != "" {
		fmt.Fprintf(w, "\nhub: %s\n", whole(p.Hub))
	}
	return nil
}
