package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// What a project with a Coordinator keeps to it and the user: opening its
// Epics, taking them over, closing, reviving, and unlinking them. One rule says
// so (barred), read from the appointment and from who holds the project, and each
// of those commands asks it under the lock that commits what it does.

const (
	// reasonCoordinated: the Epic is of a project whose Coordinator the caller
	// is not.
	reasonCoordinated = "coordinated"
	// reasonProjectRepository: an Epic of no project in a repository of a project that
	// has a Coordinator.
	reasonProjectRepository = "project_repository"
)

// barred reports whether the project of d has a Coordinator and op is neither
// it nor the user. holder is who holds the project now, whatever the caller read
// before; ok says that anybody does.
func (e Env) barred(op Operator, d core.Project) (holder agent, ok, barred bool, err error) {
	if op.User() || d.IsZero() {
		return holder, false, false, nil
	}
	if _, stands, err := e.appointed(d); err != nil || !stands {
		return holder, false, false, err
	}
	recs, err := e.agents()
	if err != nil {
		return holder, false, false, err
	}
	holder, ok = projectHolder(recs, d)
	return holder, ok, !ok || op.Agent == nil || !sameBinding(holder, *op.Agent), nil
}

// refuseCoordinated refuses op an act on an Epic of d's project that is its
// Coordinator's and the user's (barred).
func (e Env) refuseCoordinated(op Operator, d core.Project) error {
	holder, ok, barred, err := e.barred(op, d)
	if err != nil || !barred {
		return err
	}
	who := "nobody holds it now"
	if ok {
		who = string(holder.Handle)
	}
	f := refusal(fault.Conflict, reasonCoordinated, "the project %s has a Coordinator (%s): only it and the user open, take over, close, revive, or unlink an Epic of the project", d.Name, who).
		With("project", d.Name).WithHint("write to the project what should happen; the Coordinator does it").WithNext(projectSendNext(d))
	if ok {
		f = f.With("holder", string(holder.Handle))
	}
	return f
}

// projectSendNext is the command that writes to d.
func projectSendNext(d core.Project) string {
	return "corex project send " + shellQuote(d.Name) + " --hub " + shellQuote(d.Hub) + " --body \"…\""
}

// refuseCoordinatedEpic is refuseCoordinated for the project the Epic session
// belongs to, in each Hub that has it.
func (e Env) refuseCoordinatedEpic(op Operator, session string) error {
	if op.User() {
		return nil
	}
	links, err := e.linksToEpic(session)
	if err != nil {
		return err
	}
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return err
	}
	hubs := []core.HubKey{lc.Hub}
	for _, l := range links {
		hubs = append(hubs, l.Hub)
	}
	for _, hub := range hubs {
		if hub == "" {
			continue
		}
		owner, err := e.ownerOf(hub, session)
		if err != nil {
			return err
		}
		if err := e.refuseCoordinated(op, owner.Project); err != nil {
			return err
		}
	}
	return nil
}

// refuseTake is refuseCoordinated for the take of an Epic of d by me. On the
// user's words an agent of no project takes it all the same; the holder of
// another project never does, since the Epic would change projects.
func (e Env) refuseTake(op Operator, d core.Project, r TakeRequest) error {
	err := e.refuseCoordinated(op, d)
	f, ok := fault.As(err)
	if !ok || f.Details["reason"] != reasonCoordinated || op.Agent != nil && !op.Agent.Project.IsZero() {
		return err
	}
	if r.Force && strings.TrimSpace(r.Asked) != "" {
		return nil
	}
	return f.WithHint("write to the project what should happen; when the user says that you should have the Epic, take it with --force and their words (--asked)")
}

// refuseOpen refuses the Epic op would open in dir for the project d of the Hub
// directory hub, or for no project: one of an appointed project its Coordinator or
// the user does not open, and, unless free, one of no project in a repository of
// such a project. That one is the project's work with nobody it reports to.
func (e Env) refuseOpen(ctx context.Context, op Operator, hub, dir string, d core.Project, free bool) error {
	if !d.IsZero() {
		return e.refuseCoordinated(op, d)
	}
	if free || hub == "" {
		return nil
	}
	appointments, err := e.appointmentsOf(hub)
	if err != nil {
		return err
	}
	appointments = slices.DeleteFunc(appointments, func(a store.Appointment) bool { return len(a.Repos) == 0 })
	if len(appointments) == 0 {
		return nil
	}
	repo, err := repositoryOf(ctx, dir)
	if err != nil {
		return fmt.Errorf("which project %s is of: %w", dir, err)
	}
	for _, a := range appointments {
		if !slices.ContainsFunc(a.Repos, func(r store.Repository) bool { return sameRepository(r, repo) }) {
			continue
		}
		f := refusal(fault.Conflict, reasonProjectRepository, "%s is a repository of the project %s, which has a Coordinator, and this Epic is for no project", repo.Dir, a.Project.Name).
			With("project", a.Project.Name).WithNext(projectSendNext(a.Project))
		if op.User() {
			return f.WithHint("write to the project what the Epic is for, open it for the project with --project " + shellQuote(a.Project.Name) + ", or outside it with --no-project")
		}
		return f.WithHint("write to the project what the Epic is for, or, when it is no work of the project, open it with --no-project")
	}
	return nil
}

// sameRepository reports whether what is in the directory b names is in the
// repository a: by the Git directory they share, or, for a directory in no
// repository, when it is a or inside it.
func sameRepository(a, b store.Repository) bool {
	if a.Common != "" || b.Common != "" {
		return a.Common == b.Common
	}
	return fsutil.DirWithin(b.Dir, a.Dir)
}

// EpicBeside is an open Epic that another agent, or a project, of the Hub has in
// the repository an Epic is opened in. Owner is the agent, or who holds Project
// now.
type EpicBeside struct {
	SessionID string      `json:"session_id"`
	Name      string      `json:"name,omitempty"`
	Owner     core.Handle `json:"owner,omitempty"`
	Project   string      `json:"project,omitempty"`
	OpenedAt  time.Time   `json:"opened_at,omitzero"`
}

// epicsBeside are the Epics of hub others than mine have open in the
// repository of dir, but for session. The records keep the directory an Epic
// was opened in, so Git is asked for the repository of each, once.
func (e Env) epicsBeside(ctx context.Context, hub core.HubKey, mine epicOwner, dir, session string) ([]EpicBeside, error) {
	if hub == "" {
		return nil, nil
	}
	links, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	var here store.Repository
	known := map[string]store.Repository{}
	seen := map[string]bool{session: true}
	var out []EpicBeside
	for _, l := range links {
		id := l.Epic.SessionID
		if l.Hub.Dir() != hub.Dir() || seen[id] {
			continue
		}
		seen[id] = true
		if st, err := e.epicStateOf(id); err != nil {
			return out, err
		} else if st != epicOpen {
			continue
		}
		owner, err := e.ownerOf(l.Hub, id)
		if err != nil {
			return out, err
		}
		lc, _, err := e.Store.EpicLifecycle(id)
		if err != nil {
			return out, err
		}
		if owner.none() || owner.is(mine) || lc.Dir == "" {
			continue
		}
		if here.Dir == "" {
			if here, err = repositoryOf(ctx, dir); err != nil {
				return out, err
			}
		}
		repo, ok := known[lc.Dir]
		if !ok {
			// A directory that is gone is in no repository anybody works in.
			repo, _ = repositoryOf(ctx, lc.Dir)
			known[lc.Dir] = repo
		}
		if repo.Dir == "" || repo.Common != here.Common || repo.Common == "" && repo.Dir != here.Dir {
			continue
		}
		x := EpicBeside{SessionID: id, Name: lc.Name, Project: owner.Project.Name, OpenedAt: lc.OpenedAt}
		if a, live, err := e.hearer(l.Hub, owner, 0); err != nil {
			return out, err
		} else if live {
			x.Owner = a.Handle
		} else {
			x.Owner = owner.Handle
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b EpicBeside) int { return a.OpenedAt.Compare(b.OpenedAt) })
	return out, nil
}
