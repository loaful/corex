package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// A desk (core.Desk) is two facts, each written in one place. Which desk an
// agent has is its identity's, recorded at the handle's first adoption and
// never changed. Who holds a desk is a lease's: at most one live lease holds
// it, decided as the lease is committed (sitDown), so a holder that leaves or
// dies leaves the desk free with no record to clear, and an agent that found
// it held gets it at its next adoption at the earliest.

// deskIn is the desk whose folder is cwd, in the Hub directory hub; ok is
// false for every other directory, one inside a desk's folder included.
func deskIn(hub, cwd string) (d core.Desk, ok bool, err error) {
	if hub == "" || cwd == "" {
		return core.Desk{}, false, nil
	}
	dir, err := fsutil.ResolvePath(cwd)
	if err != nil {
		return core.Desk{}, false, err
	}
	desks, err := os.Stat(core.DesksDir(hub))
	if errors.Is(err, fs.ErrNotExist) {
		return core.Desk{}, false, nil
	}
	if err != nil {
		return core.Desk{}, false, err
	}
	if up, err := os.Stat(filepath.Dir(dir)); err != nil || !os.SameFile(up, desks) {
		return core.Desk{}, false, err
	}
	return deskNamed(hub, filepath.Base(dir))
}

// deskNamed is the desk name of the Hub directory hub, while it has a folder.
// On a filesystem that takes several spellings for one folder (macOS), the
// desk has the folder's own: one folder is never two desks.
func deskNamed(hub, name string) (d core.Desk, ok bool, err error) {
	if hub == "" || !core.ValidDeskName(name) {
		return core.Desk{}, false, nil
	}
	asked, err := os.Lstat(core.Desk{Hub: hub, Name: name}.Folder())
	if errors.Is(err, fs.ErrNotExist) {
		return core.Desk{}, false, nil
	}
	if err != nil || !asked.IsDir() {
		return core.Desk{}, false, err
	}
	all, err := desksOf(hub)
	if err != nil {
		return core.Desk{}, false, err
	}
	if d := (core.Desk{Hub: hub, Name: name}); slices.Contains(all, d) {
		return d, true, nil
	}
	for _, d := range all {
		if st, err := os.Lstat(d.Folder()); err == nil && os.SameFile(st, asked) {
			return d, true, nil
		}
	}
	return core.Desk{}, false, nil
}

// desksOf lists the desks of the Hub directory hub, by name: each folder
// directly under its projects directory. A link to a folder is none, since an
// agent opened there works elsewhere.
func desksOf(hub string) ([]core.Desk, error) {
	ents, err := os.ReadDir(core.DesksDir(hub))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []core.Desk
	for _, ent := range ents {
		if ent.IsDir() && core.ValidDeskName(ent.Name()) {
			out = append(out, core.Desk{Hub: hub, Name: ent.Name()})
		}
	}
	return out, nil
}

// holds reports whether a holds the desk d now.
func (a agent) holds(d core.Desk) bool {
	return !d.IsZero() && a.Live() && a.lease.HoldsDesk && a.Desk == d
}

// offDesk reports whether a has a desk and does not hold it.
func (a agent) offDesk() bool { return !a.Desk.IsZero() && !a.holds(a.Desk) }

// deskHolder is the agent among recs that holds d.
func deskHolder(recs []agent, d core.Desk) (agent, bool) {
	i := slices.IndexFunc(recs, func(r agent) bool { return r.holds(d) })
	if i < 0 {
		return agent{}, false
	}
	return recs[i], true
}

// deskProbeFor bounds how long Rex is asked whether the holder of a desk is
// still there. The one who asks is another agent, whose own start waits for
// the answer.
const deskProbeFor = time.Second

// deskHolderGone is ghostReason of cur, which holds a desk. One Rex does not
// answer for in time still holds it.
func (e Env) deskHolderGone(ctx context.Context, cur agent) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, deskProbeFor)
	defer cancel()
	return e.ghostReason(ctx, cur)
}

// probeDeskHolder judges, for a probe, the other agent that holds d; nil when
// none does.
func (e Env) probeDeskHolder(ctx context.Context, recs []agent, d core.Desk, self core.Handle) *holderVerdict {
	cur, ok := deskHolder(recs, d)
	if !ok || cur.Handle == self {
		return nil
	}
	reason, gone := e.deskHolderGone(ctx, cur)
	return &holderVerdict{holder: cur, reason: reason, gone: gone}
}

// sitDown decides whether the agent about to be leased l, whose desk is d,
// holds it from this adoption on: when nobody else does, when the one that
// does is in l's block, which l replaces, or when it was proven gone (judged,
// by the probe), which releases and returns it. A holder the probe did not
// judge was adopted or moved since, so it lives. A desk whose holder is being
// replaced is kept for the agent that starts there (keptFrom). The caller holds
// LockLifecycle and commits l before it lets go, so of two agents that sit
// down at once one finds the other.
func (e Env) sitDown(d core.Desk, l store.Lease, judged *holderVerdict, at time.Time) (holds bool, left *agent, err error) {
	if kept, err := e.keptFrom(d, l.Handle); err != nil || kept {
		return false, nil, err
	}
	recs, err := e.agents()
	if err != nil {
		return false, nil, err
	}
	cur, ok := deskHolder(recs, d)
	switch {
	case !ok || cur.Handle == l.Handle || cur.Server == l.Server && cur.BlockID == l.BlockID:
		return true, nil, nil
	case judged == nil || !judged.gone || !sameGhost(cur, judged.holder):
		return false, nil, nil
	}
	gone, err := e.releaseLease(cur, store.Departure{Reason: judged.reason, At: at, Unfinished: true})
	if err != nil {
		return false, nil, fmt.Errorf("release %s, which held the project %s: %w", cur.Handle, d.Name, err)
	}
	fmt.Fprintf(Diagnostics, "%s left the project %s (%s)\n", cur.Handle, d.Name, judged.reason)
	return true, &gone, nil
}

// Refusals of what a desk does not let its agent do.
const (
	// reasonOffDesk: the caller's own desk is not its to act for.
	reasonOffDesk = core.ReasonOffDesk
	// reasonOtherDesk: the holder of one desk opens no Epic for another.
	reasonOtherDesk = "other_project"
)

// refuseOffDesk refuses what a, which has a desk it does not hold, may not do
// until it does; nil for every other agent.
func (e Env) refuseOffDesk(a agent, what string) error {
	if !a.offDesk() {
		return nil
	}
	recs, err := e.agents()
	if err != nil {
		return err
	}
	holder, ok := deskHolder(recs, a.Desk)
	if !ok {
		key, err := e.hubOfSession(a.SessionID)
		if err != nil {
			return err
		}
		when := "nobody holds the project now, and it gets it at its next start (/clear, or open it again)"
		if _, appointed, err := e.appointed(a.Desk); err != nil {
			return err
		} else if appointed {
			when = "nobody holds the project now, and it gets it at the user's next prompt to it"
		}
		if key.Dir() != a.Desk.Hub {
			when = "a project is held in a Rex session of its Hub, " + a.Desk.Hub + ", which this one is not"
		}
		return refusal(fault.Conflict, reasonOffDesk, "%s is of the project %s and does not hold it, so it %s: %s", a.Handle, a.Desk.Name, what, when).
			With("project", a.Desk.Name)
	}
	return refusal(fault.Conflict, reasonOffDesk, "%s is of the project %s, which %s holds, so it %s: ask %s", a.Handle, a.Desk.Name, holder.Handle, what, holder.Handle).
		With("project", a.Desk.Name).With("holder", string(holder.Handle)).
		WithNext(fmt.Sprintf("corex mail send --to %s --subject \"…\" --body \"…\"", holder.Handle))
}

// deskChoice is the desk an `epic open` is for: Named by --desk, or the one
// its opener holds. Refused is why nothing may be opened for it, said only
// once the op id is known to have opened nothing: a retry starts nothing, so
// it is asked nothing.
type deskChoice struct {
	core.Desk
	Named   bool
	Refused error
}

// openDesk is the desk an Epic that op opens, linked to the Hub directory
// hubDir, belongs to. A holder opens for its own desk only, and an agent of a
// desk it does not hold opens nothing; any other opener may name (flag) any
// desk that has a folder, or say that the Epic is for none.
func (e Env) openDesk(op Operator, hubDir, flag string, none bool) (c deskChoice, err error) {
	if none && flag != "" {
		return c, fmt.Errorf("%w: an Epic is for the project --project names, or with --no-project for none", ErrUsage)
	}
	c.Named = flag != ""
	if op.Personal() && !op.Agent.Desk.IsZero() {
		c.Desk = op.Agent.Desk
		if c.Refused = e.refuseOffDesk(*op.Agent, "opens no Epic"); c.Refused != nil {
			hubDir = c.Desk.Hub
		} else if none {
			c.Refused = fmt.Errorf("%w: %s holds the project %s, and what it opens is for that project: leave --no-project out", ErrUsage, op.Agent.Handle, c.Desk.Name)
		}
	}
	if !c.Named {
		return c, nil
	}
	if hubDir == "" {
		c.Desk = core.Desk{Name: flag}
		c.Refused = refusal(fault.FailedPrecondition, "no_hub", "--project names a project of a Hub, and no Hub directory is configured").WithNext("corex hub list")
		return c, nil
	}
	own := c.Desk
	named, found, err := deskNamed(hubDir, flag)
	if err != nil {
		return c, fmt.Errorf("find the project %s: %w", flag, err)
	}
	if c.Desk = named; !found {
		c.Desk = core.Desk{Hub: hubDir, Name: flag}
	}
	switch {
	case c.Refused != nil || c.Desk == own:
	case !found:
		c.Refused = noSuchDesk(hubDir, flag)
	case !own.IsZero():
		c.Refused = e.refuseOtherDesk(*op.Agent, c.Desk)
	}
	return c, nil
}

// refuseOtherDesk refuses the Epic that a, the holder of a desk, would open
// for the desk d, and says how to reach d.
func (e Env) refuseOtherDesk(a agent, d core.Desk) error {
	recs, err := e.agents()
	if err != nil {
		return err
	}
	f := refusal(fault.Conflict, reasonOtherDesk, "%s holds the project %s and opens Epics for no other", a.Handle, a.Desk.Name).With("project", d.Name).
		WithNext("corex project send " + shellQuote(d.Name) + " --body \"…\"")
	if holder, ok := deskHolder(recs, d); ok {
		return f.With("holder", string(holder.Handle)).
			WithHint(fmt.Sprintf("write to the project %s what the Epic is for: %s holds it", d.Name, holder.Handle))
	}
	if _, ok, err := e.appointed(d); err != nil {
		return err
	} else if ok {
		return f.WithHint(fmt.Sprintf("write to the project %s what the Epic is for: nobody holds it now, and the message opens its Coordinator", d.Name))
	}
	return f.WithHint(fmt.Sprintf("write to the project %s what the Epic is for: nobody holds it now, and the message waits for the agent the user opens in %s", d.Name, d.Folder()))
}

// noSuchDesk refuses a name that is no desk of the Hub directory hub.
func noSuchDesk(hub, name string) *fault.Error {
	return fault.New(fault.NotFound, "the Hub %s has no project %q: a project is a folder directly under %s", hub, name, core.DesksDir(hub)).
		With("kind", "project").WithNext("corex project list")
}

// noHubForDesk refuses a desk command that no Hub directory answers.
func noHubForDesk() *fault.Error {
	return fault.New(fault.FailedPrecondition, "a project is a folder of a Hub, and no Hub directory is configured").
		With("reason", "no_hub").WithNext("corex hub list")
}

// deskNotice is what rec's start notice says of its desk: held to its holder,
// said to an agent that has the desk and does not hold it, and neither to one
// that has none.
func (e Env) deskNotice(rec agent) (said string, held *core.HeldDesk) {
	switch {
	case rec.Desk.IsZero():
		return "", nil
	case rec.holds(rec.Desk):
		epics, err := e.deskEpics(rec.Desk)
		if err != nil {
			fmt.Fprintf(Diagnostics, "the open Epics of the project %s: %v\n", rec.Desk.Name, err)
		}
		lines := make([]core.DeskItem, len(epics))
		for i, x := range epics {
			lines[i] = x.item()
		}
		open, err := e.openMessages(rec.Desk.Hub)
		if err != nil {
			fmt.Fprintf(Diagnostics, "%v\n", err)
		}
		var messages []core.DeskItem
		for _, m := range open[rec.Desk.Name] {
			messages = append(messages, core.DeskItem{Full: m.line(), Short: fmt.Sprintf("hub:%d", m.Seq)})
		}
		return "", &core.HeldDesk{Desk: rec.Desk, Messages: messages, Epics: lines}
	}
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "who holds the project %s: %v\n", rec.Desk.Name, err)
	}
	_, appointed, err := e.appointed(rec.Desk)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the appointment of the project %s: %v\n", rec.Desk.Name, err)
	}
	if holder, ok := deskHolder(recs, rec.Desk); ok {
		return core.BystanderNotice(rec.Desk, holder.Handle, appointed), nil
	}
	key, err := e.hubOfSession(rec.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the Hub of %s: %v\n", rec.SessionID, err)
	}
	return core.EmptyDeskNotice(rec.Desk, key.Dir() == rec.Desk.Hub, appointed), nil
}

// DeskEpic is an open Epic of a desk, and what waits on it.
type DeskEpic struct {
	SessionID      string     `json:"session_id"`
	Name           string     `json:"name,omitempty"`
	LifecycleState string     `json:"lifecycle_state,omitempty"`
	Waits          []TakeWait `json:"waits"`
	what           []string
}

// item is x in its holder's start notice: every entry that waits, with what it
// is, and in short by its number alone.
func (x DeskEpic) item() core.DeskItem {
	name := func(most int) string {
		if x.Name == "" {
			return x.SessionID
		}
		return oneLine(x.Name, most) + " (" + x.SessionID + ")"
	}
	if len(x.Waits) == 0 {
		return core.DeskItem{Full: name(notifySummaryMax) + ": nothing waits", Short: name(deskNameShort)}
	}
	var full, short []string
	for i, w := range x.Waits {
		seq := fmt.Sprintf("hub:%d", w.Seq)
		full, short = append(full, seq+" "+x.what[i]), append(short, seq)
	}
	return core.DeskItem{Full: name(notifySummaryMax) + ": " + strings.Join(full, "; "), Short: name(deskNameShort) + ": " + strings.Join(short, " ")}
}

// deskNameShort is the length of an Epic's name in a start notice that cannot
// say everything.
const deskNameShort = 24

// deskEpics is every open Epic that belongs to d, with the entries nothing has
// answered (epicWaits), those that wait first and then by name.
func (e Env) deskEpics(d core.Desk) ([]DeskEpic, error) {
	links, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	out := []DeskEpic{}
	for _, l := range links {
		session := l.Epic.SessionID
		if l.Hub == "" || l.Hub.Dir() != d.Hub || slices.ContainsFunc(out, func(x DeskEpic) bool { return x.SessionID == session }) {
			continue
		}
		if owner, err := e.ownerOf(l.Hub, session); err != nil {
			return nil, err
		} else if owner.Desk != d {
			continue
		}
		if st, err := e.epicStateOf(session); err != nil {
			return nil, err
		} else if st != epicOpen {
			continue
		}
		lc, _, err := e.Store.EpicLifecycle(session)
		if err != nil {
			return nil, err
		}
		waits, err := e.epicWaits(l.Hub, session)
		if err != nil {
			return nil, err
		}
		x := DeskEpic{SessionID: session, Name: lc.Name, LifecycleState: lc.State, Waits: takeWaits(waits)}
		for _, w := range waits {
			x.what = append(x.what, entryWhat(w))
		}
		out = append(out, x)
	}
	slices.SortStableFunc(out, func(a, b DeskEpic) int {
		return cmp.Or(cmp.Compare(min(len(b.Waits), 1), min(len(a.Waits), 1)), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}

// DeskSeat is a desk as a command's result names it: its folder, which an
// agent is opened in to work there, and who holds it, nil for nobody.
type DeskSeat struct {
	Name   string       `json:"name"`
	Folder string       `json:"folder"`
	Holder *core.Handle `json:"holder"`
}

// DeskView is a desk as `desk list` shows it.
type DeskView struct {
	DeskSeat
	// Page is the page of the folder, which corex does not read.
	Page string `json:"page"`
	// Missing says the folder is gone while open Epics still belong to the
	// desk, or messages wait there.
	Missing bool `json:"missing,omitempty"`
	// Appointed is the user's word that the project has a Coordinator, absent
	// while it has none.
	Appointed *AppointmentView `json:"appointed,omitempty"`
	// Coordinator is who it is and, while nobody is there, why; absent like
	// Appointed.
	Coordinator *CoordinatorView `json:"coordinator,omitempty"`
	// Epics are the desk's open Epics.
	Epics []DeskEpic `json:"epics"`
	// Messages are the messages to the desk that nothing has answered.
	Messages []DeskMessage `json:"messages"`
}

// seatOf is d with whoever holds it now. One whose pane or process is gone
// holds nothing, whether or not its lease was collected yet; one Rex cannot
// speak for still does.
func (e Env) seatOf(ctx context.Context, d core.Desk) (DeskSeat, error) {
	seat := DeskSeat{Name: d.Name, Folder: d.Folder()}
	recs, err := e.agents()
	if err != nil {
		return seat, err
	}
	if cur, ok := deskHolder(recs, d); ok {
		if _, gone := e.deskHolderGone(ctx, cur); !gone {
			seat.Holder = &cur.Handle
		}
	}
	return seat, nil
}

// seatNamed is the seat of the desk name of hub for an Epic's result, nil for
// no desk or one that cannot be read, which is reported.
func (e Env) seatNamed(ctx context.Context, d core.Desk) *DeskSeat {
	if d.IsZero() {
		return nil
	}
	seat, err := e.seatOf(ctx, d)
	if err != nil {
		fmt.Fprintf(Diagnostics, "who holds the project %s: %v\n", d.Name, err)
	}
	return &seat
}

// ListDesks lists the desks of the Operator's Hub: each that has a folder,
// and each that an open Epic still belongs to, a message still waits at, or an
// appointment still names. name, when given, picks one.
func (e Env) ListDesks(ctx context.Context, getenv func(string) string, hub, name string) ([]DeskView, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return nil, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: hub})
	if err != nil {
		return nil, err
	}
	if scope.hubDir == "" {
		return nil, noHubForDesk()
	}
	desks, err := desksOf(scope.hubDir)
	if err != nil {
		return nil, err
	}
	folders := len(desks)
	links, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		if l.Hub == "" || l.Hub.Dir() != scope.hubDir {
			continue
		}
		if o := e.linkOwner(l); !o.Desk.IsZero() && !slices.Contains(desks, o.Desk) {
			desks = append(desks, o.Desk)
		}
	}
	appointments, err := e.appointmentsOf(scope.hubDir)
	if err != nil {
		return nil, err
	}
	for _, a := range appointments {
		if !slices.Contains(desks, a.Desk) {
			desks = append(desks, a.Desk)
		}
	}
	messages, err := e.openMessages(scope.hubDir)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(messages)) {
		if d := (core.Desk{Hub: scope.hubDir, Name: name}); !slices.Contains(desks, d) {
			desks = append(desks, d)
		}
	}
	out := []DeskView{}
	for i, d := range desks {
		if name != "" && d.Name != name {
			continue
		}
		epics, err := e.deskEpics(d)
		if err != nil {
			return nil, err
		}
		waiting := messages[d.Name]
		if waiting == nil {
			waiting = []DeskMessage{}
		}
		var appointed *AppointmentView
		if i := slices.IndexFunc(appointments, func(a store.Appointment) bool { return a.Desk == d }); i >= 0 {
			appointed = viewAppointment(appointments[i])
		}
		if i >= folders && len(epics)+len(waiting) == 0 && appointed == nil {
			continue
		}
		seat, err := e.seatOf(ctx, d)
		if err != nil {
			return nil, err
		}
		v := DeskView{DeskSeat: seat, Page: d.Page(), Missing: i >= folders, Appointed: appointed, Epics: epics, Messages: waiting}
		if appointed != nil {
			o, _, err := e.Store.DeskOpening(d)
			if err != nil {
				return nil, err
			}
			c := viewCoordinator(true, seat, o, false)
			v.Coordinator = &c
		}
		out = append(out, v)
	}
	if name != "" && len(out) == 0 {
		return nil, noSuchDesk(scope.hubDir, name)
	}
	return out, nil
}
