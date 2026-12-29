package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// The Epic state projection is what `corex epic state` reads: one Epic's
// committed record (store.EpicState: lifecycle, stop, the lead's declared
// progress, the interventions, and the origin contract from revision 1 of its
// grant), and `corex hub watch --since` reads the changes a Hub's journal has
// of its Epics (store.JournalSince). Both are read-only: nothing is written,
// and neither asks Rex, amq, or git.

// EpicStateView is one Epic as the projection shows it.
type EpicStateView struct {
	Schema               int                  `json:"schema"`
	SessionID            string               `json:"session_id"`
	StateSeq             int64                `json:"state_seq"`
	UpdatedAt            time.Time            `json:"updated_at"`
	Hub                  string               `json:"hub,omitempty"`
	Lifecycle            *ShownLifecycle      `json:"lifecycle,omitempty"`
	Stopped              bool                 `json:"stopped,omitempty"`
	OriginContract       string               `json:"origin_contract,omitempty"`
	OriginContractSHA256 string               `json:"origin_contract_sha256,omitempty"`
	GrantRevision        int                  `json:"grant_revision,omitempty"`
	Progress             *store.EpicProgress  `json:"progress,omitempty"`
	Interventions        []store.Intervention `json:"interventions"`
	AsOf                 time.Time            `json:"as_of"`
}

// InterventionOf returns the intervention of id of the view, nil for none.
func (v *EpicStateView) InterventionOf(id string) *store.Intervention {
	if i := slices.IndexFunc(v.Interventions, func(x store.Intervention) bool { return x.ID == id }); i >= 0 {
		return &v.Interventions[i]
	}
	return nil
}

// EpicStateRequest is what `corex epic state` asks: one Epic (Session), or
// with All every Epic the caller's Hub holds (Hub names a Hub directory for a
// caller outside a personal agent's pane).
type EpicStateRequest struct {
	Session string
	Hub     string
	All     bool
}

// EpicStatesResult is the snapshot: the Epics in session order, the Hub it
// was read within, and the journal cursor of that Hub when the snapshot was
// taken.
//
// The consumer contract, with WatchHub, is two rules. A consumer holds each
// Epic's revision (StateSeq) from the snapshot, and takes a change only when
// the change's Rev is newer than the revision it holds: a change committed
// before the snapshot was taken, whose publish came after it, has a Rev the
// snapshot already shows, so it adds nothing. A change whose Rev is newer
// names what happened (opened, resolved, escalated, updated: the ids) and the
// Epic's state now holds it: the consumer re-reads that Epic (`epic state
// <session>`) for what it shows. Every visible transition of an intervention
// notes a change, so a consumer of the journal never has to guess one.
type EpicStatesResult struct {
	Hub    string          `json:"hub,omitempty"`
	Cursor int64           `json:"cursor"`
	Items  []EpicStateView `json:"items"`
	Total  int             `json:"total"`
	AsOf   time.Time       `json:"as_of"`
}

// EpicStateOf reads one Epic's projection: its state record, the lifecycle it
// names, and the origin contract revision 1 of its grant recorded.
func (e Env) EpicStateOf(session string) (EpicStateView, error) {
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil {
		return EpicStateView{}, err
	}
	if !ok {
		return EpicStateView{}, fault.New(fault.NotFound, "no state was committed for %s: no Epic of that session has one yet (it is written when the Epic opens or an intervention is recorded)", session).
			With("kind", "epic_state")
	}
	return e.epicStateView(st)
}

// epicStateView is st as the projection shows it.
func (e Env) epicStateView(st store.EpicState) (EpicStateView, error) {
	v := EpicStateView{Schema: st.Schema, SessionID: st.SessionID, StateSeq: st.StateSeq, UpdatedAt: st.UpdatedAt,
		GrantRevision: st.GrantRevision, Progress: st.Progress, Interventions: st.Interventions,
		OriginContract: st.OriginContract, OriginContractSHA256: st.OriginContractSHA256, AsOf: e.Now().UTC()}
	// The stop is a latch of its own (store.EpicStop), orthogonal to the
	// lifecycle; the projection shows it as it stands.
	if _, stopped, err := e.Store.EpicStop(st.SessionID); err != nil {
		return v, err
	} else {
		v.Stopped = stopped
	}
	if v.Interventions == nil {
		v.Interventions = []store.Intervention{}
	}
	if st.Lifecycle != nil {
		v.Lifecycle = showLifecycle(*st.Lifecycle)
	} else if lc, ok, err := e.Store.EpicLifecycle(st.SessionID); err != nil {
		return v, err
	} else if ok {
		v.Lifecycle = showLifecycle(lc)
	}
	if hub, err := e.epicHub(st.SessionID); err != nil {
		return v, err
	} else if hub != "" {
		v.Hub = hub.Dir()
	}
	// The origin contract is revision 1's: the path and digest the Epic was
	// opened with, whatever later revisions of the grant say.
	if st.OriginContract == "" {
		if g, ok, err := e.Store.Grant(st.SessionID); err != nil {
			return v, err
		} else if ok {
			v.OriginContract, v.OriginContractSHA256 = g.Contract, g.ContractSHA256
		}
	}
	if v.GrantRevision == 0 {
		if chain, err := e.grantChain(st.SessionID); err == nil && len(chain.Links) > 0 {
			v.GrantRevision = chain.Head().Revision
		}
	}
	return v, nil
}

// epicOfHub reports whether the Epic session is one the Hub directory dir
// holds: the Hubs its lifecycle and its links name (epicHubDirs), which are
// the Hubs its changes go to (hubTargets). The snapshot and the change stream
// speak of the same Epics: an Epic of the Hub's snapshot has the Hub as a
// target of its changes.
func (e Env) epicOfHub(session, dir string) (bool, error) {
	dirs, err := e.epicHubDirs(session)
	if err != nil {
		return false, err
	}
	return slices.Contains(dirs, dir), nil
}

// EpicStates reads the Epics the caller's Hub holds (EpicStatesRequest.All),
// or the one it names (epicOfHub). For a caller outside a personal agent's
// pane the Hub and the personal agent named are the Operator's, as `hub
// inbox` takes them.
func (e Env) EpicStates(ctx context.Context, getenv func(string) string, r EpicStateRequest) (EpicStatesResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return EpicStatesResult{}, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return EpicStatesResult{}, err
	}
	res := EpicStatesResult{Hub: scope.hubDir, Items: []EpicStateView{}, AsOf: e.Now().UTC()}
	if scope.hubDir != "" {
		// The cursor is read before the states, so the snapshot is never
		// behind its own cursor: a change the journal does not hold yet is
		// one the states already show.
		_, last, _, err := e.Store.JournalSince(scope.hubDir, 0, 0)
		if err != nil {
			return res, fmt.Errorf("the journal of %s: %w", scope.hubDir, err)
		}
		res.Cursor = last
	}
	if !r.All {
		if r.Session == "" {
			return res, fmt.Errorf("%w: name the Epic session, or --all", ErrUsage)
		}
		if scope.hubDir != "" {
			if ok, err := e.epicOfHub(r.Session, scope.hubDir); err != nil {
				return res, err
			} else if !ok {
				return res, refused(fmt.Sprintf("the projection of %s reading %s", cockpitWhose(scope), r.Session), core.Decision{Reason: core.ReasonNotLinked})
			}
		}
		v, err := e.EpicStateOf(r.Session)
		if err != nil {
			return res, err
		}
		res.Items, res.Total = []EpicStateView{v}, 1
		return res, nil
	}
	states, err := e.Store.EpicStates()
	if err != nil {
		return res, err
	}
	for _, st := range states {
		if scope.hubDir != "" {
			if ok, err := e.epicOfHub(st.SessionID, scope.hubDir); err != nil {
				return res, err
			} else if !ok {
				continue
			}
		}
		v, err := e.epicStateView(st)
		if err != nil {
			return res, err
		}
		res.Items = append(res.Items, v)
	}
	res.Total = len(res.Items)
	return res, nil
}

// HubWatchRequest is what `corex hub watch --since` asks: the changes of a
// Hub's journal after Since, at most Limit of them (0 for all of them).
type HubWatchRequest struct {
	Hub   string
	Since int64
	Limit int
}

// HubWatchResult is the changes after the cursor: in journal order, the cursor
// to ask from next, and whether the cursor names changes the journal does not
// hold (Gap: the consumer takes `corex epic state --all` and starts again from
// its cursor). A cursor the journal honours never has Gap, and a gap never
// carries changes the consumer would take for the whole of what it missed.
// A change's Rev is the Epic's revision after its commit (EpicStatesResult's
// contract for consumers).
type HubWatchResult struct {
	Hub        string               `json:"hub"`
	Since      int64                `json:"since"`
	Changes    []store.JournalEntry `json:"changes"`
	NextCursor int64                `json:"next_cursor"`
	Gap        bool                 `json:"gap,omitempty"`
}

// WatchHub reads a Hub's change journal after r.Since, as read-only as `hub
// inbox`.
func (e Env) WatchHub(ctx context.Context, getenv func(string) string, r HubWatchRequest) (HubWatchResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return HubWatchResult{}, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return HubWatchResult{}, err
	}
	if scope.hubDir == "" {
		return HubWatchResult{}, fmt.Errorf("%w: a journal is a Hub's, and %s is of no Hub", ErrUsage, cockpitWhose(scope))
	}
	res := HubWatchResult{Hub: scope.hubDir, Since: r.Since, Changes: []store.JournalEntry{}, NextCursor: r.Since}
	entries, last, gap, err := e.Store.JournalSince(scope.hubDir, r.Since, r.Limit)
	if err != nil {
		if errors.As(err, new(*fault.Error)) {
			return res, err
		}
		return res, fmt.Errorf("the journal of %s: %w", scope.hubDir, err)
	}
	if gap {
		res.Gap, res.NextCursor = true, last
		return res, nil
	}
	res.Changes = entries
	res.NextCursor = r.Since
	if n := len(entries); n > 0 {
		res.NextCursor = entries[n-1].Seq
	}
	return res, nil
}
