package main

import (
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/loaful/corex/internal/cli"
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

// text is epic list for a person: one row per Epic (its name, session,
// lifecycle, Slice progress, latest hand-back, and the lead's narrative
// cut to a line), then the Epic worktrees not yet released. The JSON keeps
// every field; --fields picks others.
func (p epicPage) text(w io.Writer) error {
	if len(p.Items) == 0 {
		fmt.Fprintln(w, "No items.")
	} else {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSESSION\tSTATE\tPROGRESS\tHAND-BACK\tNARRATIVE")
		for _, e := range p.Items {
			state, progress, handBack, narrative := "-", "-", "-", "-"
			if e.Lifecycle != nil {
				state = cell(e.Lifecycle.State, 20)
			}
			if pr := e.Progress; pr != nil && pr.TotalSlices > 0 {
				progress = fmt.Sprintf("%d/%d", pr.DoneSlices, pr.TotalSlices)
				if pr.Percent != nil {
					progress += fmt.Sprintf(" (%d%%)", *pr.Percent)
				}
			}
			if h := e.HandBack; h != nil {
				handBack = fmt.Sprintf("#%d %s", h.Seq, h.At.Local().Format("01-02 15:04"))
			}
			if e.Narrative != nil {
				narrative = cell(e.Narrative.Text, 60)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", cell(e.Name, 40), cell(e.SessionID, 64), state, progress, handBack, narrative)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if len(p.Slots) > 0 {
		fmt.Fprintln(w, "\nEpic worktrees not yet released:")
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  STATE\tBRANCH\tPATH\tSESSION\tNEXT")
		for _, s := range p.Slots {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", cell(s.State, 20), cell(s.Branch, 80), cell(s.Path, 200), cell(s.SessionID, 64), cell(s.Next, 120))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if p.Hub != "" {
		fmt.Fprintf(w, "\nhub: %s\n", cell(p.Hub, 400))
	}
	return nil
}
