package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

type logsResult struct {
	Path      string                   `json:"path"`
	Items     []store.DiagnosticRecord `json:"items"`
	Total     int                      `json:"total"`
	Truncated bool                     `json:"truncated"`
}

func logsCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return cli.Result{}, err
	}
	s := store.Store{P: paths}
	var since time.Time
	if d := in.Duration("since", 0); d > 0 {
		since = time.Now().UTC().Add(-d)
	}
	f := store.DiagnosticFilter{
		SessionID: in.Str("session"),
		Handle:    core.Handle(in.Str("handle")),
		BlockID:   in.Str("block"),
		Source:    in.Str("source"),
		Severity:  in.Str("severity"),
		Since:     since,
		Limit:     in.Int("limit"),
	}
	items, total, truncated, err := s.ReadDiagnostics(f)
	if err != nil {
		return cli.Result{}, err
	}
	res := logsResult{
		Path:      paths.DiagnosticsLog(),
		Items:     items,
		Total:     total,
		Truncated: truncated,
	}
	return cli.Result{Data: res, Human: res.text}, nil
}

func (r logsResult) text(w io.Writer) error {
	if len(r.Items) == 0 {
		fmt.Fprintln(w, "no diagnostic records found")
		return nil
	}
	for _, it := range r.Items {
		var scope []string
		if it.SessionID != "" {
			scope = append(scope, "session="+it.SessionID)
		}
		if it.Handle != "" {
			scope = append(scope, "handle="+string(it.Handle))
		}
		if it.BlockID != "" {
			scope = append(scope, "block="+it.BlockID)
		}
		scopeStr := ""
		if len(scope) > 0 {
			scopeStr = " (" + strings.Join(scope, " ") + ")"
		}
		fmt.Fprintf(w, "%s %-8s %-8s %-24s%s %s\n",
			it.Timestamp.UTC().Format(time.RFC3339),
			strings.ToUpper(it.Severity),
			it.Source,
			it.Code,
			scopeStr,
			it.Message,
		)
		if it.Remediation != "" {
			fmt.Fprintf(w, "  remediation: %s\n", it.Remediation)
		}
	}
	if r.Truncated {
		fmt.Fprintf(w, "\nshowing %d of %d matching records\n", len(r.Items), r.Total)
	}
	return nil
}

func doctorCmd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return cli.Result{}, err
	}
	self, _ := app.SelfPath()
	env := app.Env{
		Paths:  paths,
		Store:  store.Store{P: paths},
		Now:    time.Now,
		Getenv: c.Getenv,
	}
	res, err := env.RunDoctor(app.DoctorRequest{
		SessionID: in.Str("session"),
		Since:     in.Duration("since", 24*time.Hour),
		SelfBin:   self,
	})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: func(w io.Writer) error { return doctorText(w, res) }}, nil
}

func doctorText(w io.Writer, res app.DoctorResult) error {
	if res.Healthy {
		fmt.Fprintln(w, "corex doctor: healthy")
	} else {
		fmt.Fprintf(w, "corex doctor: %d finding(s)\n", len(res.Findings))
	}
	for _, ch := range res.Checks {
		fmt.Fprintf(w, "  [%-5s] %-12s %s\n", strings.ToUpper(ch.Status), ch.Name, ch.Detail)
	}
	if len(res.Findings) > 0 {
		fmt.Fprintln(w)
		for _, f := range res.Findings {
			var scope []string
			if f.SessionID != "" {
				scope = append(scope, "session="+f.SessionID)
			}
			if f.Handle != "" {
				scope = append(scope, "handle="+string(f.Handle))
			}
			if f.BlockID != "" {
				scope = append(scope, "block="+f.BlockID)
			}
			scopeStr := ""
			if len(scope) > 0 {
				scopeStr = " (" + strings.Join(scope, " ") + ")"
			}
			fmt.Fprintf(w, "- [%s] %s/%s%s: %s\n", strings.ToUpper(f.Severity), f.Category, f.Code, scopeStr, f.Message)
			if f.Remediation != "" {
				fmt.Fprintf(w, "  fix: %s\n", f.Remediation)
			}
			if f.Command != "" {
				fmt.Fprintf(w, "  next: %s\n", f.Command)
			}
		}
	}
	return nil
}
