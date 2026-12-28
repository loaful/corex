package app

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// deferrals are the reasons the injector can defer a doorbell for, read from
// the source of the packages that decide it: each core.Outcome literal that
// is Deferred, and each deferredErr call.
func deferrals(t *testing.T) []core.Reason {
	t.Helper()
	fset := token.NewFileSet()
	consts := map[string]string{}
	var files []*ast.File
	for _, dir := range []string{"../core", "."} {
		names, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
			ast.Inspect(f, func(n ast.Node) bool {
				if v, ok := n.(*ast.ValueSpec); ok && dir == "../core" && len(v.Names) == len(v.Values) {
					for i, id := range v.Names {
						if lit, ok := v.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							consts[id.Name], _ = strconv.Unquote(lit.Value)
						}
					}
				}
				return true
			})
		}
	}
	value := func(x ast.Expr) string {
		switch x := x.(type) {
		case *ast.BasicLit:
			s, _ := strconv.Unquote(x.Value)
			return s
		case *ast.Ident:
			return consts[x.Name]
		case *ast.SelectorExpr:
			return consts[x.Sel.Name]
		}
		return ""
	}
	seen := map[core.Reason]bool{}
	var out []core.Reason
	add := func(at token.Pos, r core.Reason) {
		if r.Code == "" {
			t.Errorf("%s: a deferral whose code this test cannot read", fset.Position(at))
		} else if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "deferredErr" {
					add(n.Pos(), core.Reason{Code: value(n.Args[0])})
				}
			case *ast.FuncDecl:
				return n.Name.Name != "deferredErr" // its code is its callers'
			case *ast.CompositeLit:
				fields := map[string]ast.Expr{}
				for _, el := range n.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok {
							fields[k.Name] = kv.Value
						}
					}
				}
				if p := fields["Progress"]; p != nil && value(p) == string(core.Deferred) {
					r := core.Reason{Code: value(fields["Code"])}
					if why, ok := fields["Why"]; ok {
						if r.Why = core.Why(value(why)); r.Why == "" {
							r.Why = core.WhyStaleQuiet // core.Unknown's own reason, passed on
						}
					}
					add(n.Pos(), r)
				}
			}
			return true
		})
	}
	return out
}

// Every reason the injector can defer for reaches the lead and the desktop
// in words, under the report code it always had.
func TestEveryDeferralIsExplainedInItsAlert(t *testing.T) {
	reasons := deferrals(t)
	if len(reasons) < 20 {
		t.Fatalf("found only %d deferrals in the source: %v", len(reasons), reasons)
	}
	for _, r := range append(reasons, core.Reason{Code: "from_a_later_corex"}) {
		t.Run(r.Code+string(r.Why), func(t *testing.T) {
			e, term, orch, s, now := stuckWorld(t, "", "idle", false)
			term.rows[block] = 24
			var project []string
			e.Notify = func(_ Location, _, text string) error { project = append(project, text); return nil }
			var history []core.Attempt
			for _, at := range []time.Time{now.Add(-40 * time.Second), now.Add(-10 * time.Second)} {
				o := core.Outcome{Progress: core.Deferred, Code: r.Code, Why: r.Why, Note: "NOTE-MARKER"}
				must(t, e.Store.RecordInject("codex", o, at))
				history = append(history, core.Attempt{At: at, Outcome: o})
			}
			cause := core.CauseOf(history, now.Add(-40*time.Second))
			bare := r.Code == core.CodeAgentStateUnknown && r.Why == "" // an activity of no known type
			if known := r.Code != "from_a_later_corex" && !bare; cause.Known != known {
				t.Fatalf("known %v, want %v: %s", cause.Known, known, cause.Sentence())
			}

			want := core.ReportUndelivered
			if r.Code == core.CodeBoxNotFound {
				want = core.ReportBoxNotFound
			}
			e.watchdog(context.Background(), orch, s)
			inbox := goalInbox(t, e)
			if history[1].WaitsRightly() {
				if len(inbox) != 0 {
					t.Fatalf("an agent that waits rightly was reported: %v", inbox)
				}
				return
			}
			if len(inbox) != 1 || reported(t, e)[want].IsZero() || len(reported(t, e)) != 1 {
				t.Fatalf("reports %v, reported %v, want one %s", inbox, reported(t, e), want)
			}
			if body := mailBody(t, e, "orch-01", inbox[0]); !strings.Contains(body, cause.Sentence()) || strings.Contains(body, "NOTE-MARKER") {
				t.Fatalf("the report does not say %q, or quotes the note:\n%s", cause.Sentence(), body)
			}

			// The same history, for an agent no watchdog supervises.
			must(t, e.Store.ClearEpisode(block))
			if r.Code == core.CodeDraftInBox {
				want = core.ReportDraft
			}
			must(t, e.watchStuckDelivery(context.Background(), agent{}, recordNamed(t, e, "codex"), e.Paths.Root(), nil))
			if len(project) != 1 || !strings.Contains(project[0], r.Code) || !strings.HasSuffix(project[0], cause.Sentence()) || reported(t, e)[want].IsZero() {
				t.Fatalf("desktop %q, reported %v, want one %s saying %q", project, reported(t, e), want, cause.Sentence())
			}
			for _, l := range wdLines(t, e) {
				if strings.Contains(l.raw, "NOTE-MARKER") {
					t.Fatalf("the log quotes the note: %s", l.raw)
				}
				if (l.Step == "report" || l.Step == "report-desktop") && (l.Cause == nil || len(l.Cause.Reasons) != 1 || l.Cause.Reasons[0] != r || l.Cause.Known != cause.Known) {
					t.Fatalf("the log line does not name %v: %s", r, l.raw)
				}
			}
		})
	}
}

type wdLine struct {
	Step   string      `json:"step"`
	Detail string      `json:"detail"`
	Cause  *core.Cause `json:"cause"`
	raw    string
}

func wdLines(t *testing.T, e Env) []wdLine {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.Paths.Logs(), "watchdog.log"))
	if err != nil {
		t.Fatal(err)
	}
	var out []wdLine
	for _, raw := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		l := wdLine{raw: raw}
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
	return out
}

// A real doorbell records the status owner's pid and the kind of screen it
// saw, and the alert tells them without the status message or the screen.
func TestAnAlertTellsWhatTheDoorbellSaw(t *testing.T) {
	f := &fakeTerm{}
	st := rex.Status{State: "working", Msg: "MSG-MARKER"}
	st.Owner.PID, st.Owner.Name = fakePID+7, "NAME-MARKER"
	f.states = map[string]rex.Status{block: st}
	f.screens = map[string]string{block: "SCREEN-MARKER\n"}
	e := fixture(t, f, "m1")
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }
	arrivedAt(t, e, "codex", now)
	var project []string
	e.Notify = func(_ Location, _, text string) error { project = append(project, text); return nil }
	inject(e)
	now = now.Add(core.StuckFor + 5*time.Second)
	o := inject(e)
	want := core.Seen{Status: "working", Source: core.SignalRexStatus, StatusPID: fakePID + 7, AgentPID: os.Getpid(), Screen: core.ScreenNoBox, Rule: "no_box"}
	if o.Code != core.CodeWorkingUnconfirmed || o.Seen == nil || *o.Seen != want {
		t.Fatalf("outcome %+v saw %+v, want %+v", o, o.Seen, want)
	}
	if len(project) != 1 || strings.Contains(project[0], "MARKER") {
		t.Fatalf("desktop %q", project)
	}
	lines := wdLines(t, e)
	last := lines[len(lines)-1]
	if last.Step != "report-desktop" || last.Cause == nil || last.Cause.Seen == nil || *last.Cause.Seen != want || strings.Contains(last.raw, "MARKER") {
		t.Fatalf("log line %s", last.raw)
	}
}

// A failed Rex call quotes its arguments, the doorbell among them, in the
// outcome's note: the alert names the failure alone.
func TestAFailedRexCallIsNotQuotedInTheAlert(t *testing.T) {
	f := &fakeTerm{state: "idle"}
	e := fixture(t, f, "m1")
	bad := failingStatus{f}
	e.Rex, e.RexOn = bad, func(string) Terminal { return bad }
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }
	arrivedAt(t, e, "codex", now)
	var project []string
	e.Notify = func(_ Location, _, text string) error { project = append(project, text); return nil }
	inject(e)
	now = now.Add(core.StuckFor + 5*time.Second)
	if o := inject(e); o.Code != core.CodeRexError || o.Seen != nil || !strings.Contains(o.Note, "ARGV-MARKER") {
		t.Fatalf("outcome %+v", o)
	}
	if len(project) != 1 || !strings.Contains(project[0], "A call to Rex failed") || strings.Contains(project[0], "MARKER") {
		t.Fatalf("desktop %q", project)
	}
}

type failingStatus struct{ *fakeTerm }

func (failingStatus) ProgramStatus(context.Context, string) (rex.Status, bool, error) {
	return rex.Status{}, false, errors.New("rex block call write ARGV-MARKER: exit 1")
}

// Each way a real doorbell is accepted is recorded, and ends a stuck episode
// in words that fit it.
func TestARealDoorbellRecordsWhatItWasAcceptedOn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		basis core.AcceptBasis
		end   string
		term  *fakeTerm
		setup func(t *testing.T, e Env, f *fakeTerm)
	}{
		{"turn ledger", core.ByTurnLedger, "mail delivered (turn_ledger)", &fakeTerm{state: "idle"}, func(t *testing.T, e Env, f *fakeTerm) {
			f.wrote = func(string, string) {
				f.mu.Lock()
				f.box = ""
				f.mu.Unlock()
				rec := recordNamed(t, e, "codex")
				must(t, e.Store.PutTurn("codex", store.TurnRecord{Seq: 1, Phase: core.TurnWorking, At: e.Now(), Incarnation: rec.lease.Incarnation}))
			}
		}},
		{"status edge", core.ByStatusEdge, "mail delivered (status_edge)", &fakeTerm{state: "idle", submit: true}, nil},
		{"box emptied", core.ByBoxEmptied, "doorbell accepted (box_emptied), delivery not confirmed", &fakeTerm{states: map[string]rex.Status{block: {}}, submit: true}, nil},
		{"nothing unread", core.ByNothingUnread, "doorbell accepted (nothing_unread), delivery not confirmed", &fakeTerm{state: "idle"}, func(t *testing.T, e Env, _ *fakeTerm) {
			ids, err := amq.Unread(e.Paths.Root(), "codex")
			must(t, err)
			for _, id := range ids {
				must(t, os.Remove(filepath.Join(amq.Inbox(e.Paths.Root(), "codex"), id+".md")))
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := fixture(t, tc.term, "m1")
			if tc.setup != nil {
				tc.setup(t, e, tc.term)
			}
			rec := recordNamed(t, e, "codex")
			must(t, e.Store.PutEpisode(core.Episode{ID: "ep", Handle: rec.Handle, Block: rec.BlockID, PID: rec.pid()}))
			o := inject(e)
			if o.Progress != core.Accepted || o.Basis != tc.basis {
				t.Fatalf("outcome %+v, want accepted on %s", o, tc.basis)
			}
			hist, err := e.Store.InjectHistory("codex")
			if err != nil || len(hist) != 1 || hist[0].Basis != tc.basis || hist[0].Seen == nil {
				t.Fatalf("history %+v (%v)", hist, err)
			}
			lines := wdLines(t, e)
			if last := lines[len(lines)-1]; last.Step != "episode-end" || last.Detail != tc.end {
				t.Fatalf("log line %s, want episode-end %q", last.raw, tc.end)
			}
		})
	}
}

// A stuck lead with nobody of another family to tell is told to the desktop,
// with the cause.
func TestAStuckLeadsDesktopAlertSaysTheCause(t *testing.T) {
	e, term, orch, s, now := stuckWorld(t, "", "idle", false)
	term.rows["block:g"] = 24
	must(t, unplant(e.Store, "codex"))
	must(t, amq.Send(context.Background(), e.AMQ, e.Paths.Root(), "human", string(orch.Handle), "hi", "ping"))
	arrivedAt(t, e, string(orch.Handle), now.Add(-time.Hour))
	var project []string
	e.Notify = func(_ Location, _, text string) error { project = append(project, text); return nil }
	panes := noticePanes(&e)
	for _, at := range []time.Time{now.Add(-40 * time.Second), now.Add(-10 * time.Second)} {
		must(t, e.Store.RecordInject(orch.Handle, core.Outcome{Progress: core.Deferred, Code: core.CodeRexError}, at))
	}
	e.watchdog(context.Background(), orch, s)
	if len(project) != 1 || !strings.Contains(project[0], "orch-01: undelivered, ") || !strings.HasSuffix(project[0], "A call to Rex failed or timed out, so the pane could not be read or typed into.") {
		t.Fatalf("desktop %q", project)
	}
	wantPanes(t, panes, "block:g")
}
