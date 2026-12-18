package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A reference names a Rex session or block without its full id: an Epic's
// name or a consult's (the names their open commands took), or a unique
// prefix of the id's uuid, with or without its scheme (session:01a28ae0,
// 01a28ae0). The CLI turns each into the full id (ResolveRef) before a
// command runs, so nothing below it ever sees a reference; cli.ParseRef
// says which forms a typed reference may be.

// RefKind is what a reference names.
type RefKind string

const (
	RefSession RefKind = "session"
	RefBlock   RefKind = "block"
)

// refCandidate is one id a reference may name, with the name it goes by
// ("" for none), and whether what it names has ended (a closed Epic or
// consult), which the candidates of an ambiguity say.
type refCandidate struct {
	ID, Name string
	Ended    bool
	// Live is a candidate only Rex's listing named, no record.
	Live bool
}

// ResolveRef is the full id ref names among the sessions (RefSession) or
// blocks (RefBlock) corex knows: as name, the exact name of an Epic (its
// lifecycle, closed ones included) or a consult; as prefix, the start of
// the uuid of such an Epic's or consult's session or block, of a leased
// agent's block, or of a session or block of the Env's Rex server, so a
// pane no agent has adopted yet counts. ref is what the caller typed, for
// messages; name or prefix may be "" (cli.ParseRef). Every id either form
// matches counts, so a name that is also another id's prefix, or a name
// two Epics or consults took, is ambiguous: a conflict naming each
// candidate (reason ambiguous_ref, details.candidates). None is not_found,
// unless Rex could not say which panes it has.
func (e Env) ResolveRef(ctx context.Context, kind RefKind, ref, name, prefix string) (string, error) {
	cands, err := e.recordedRefs(kind)
	if err != nil {
		return "", err
	}
	var rexErr error
	if prefix != "" {
		var live []string
		live, rexErr = e.liveRefs(ctx, kind)
		for _, id := range live {
			cands = append(cands, refCandidate{ID: id, Live: true})
		}
	}
	scheme := string(kind) + ":"
	var found []refCandidate
	for _, c := range cands {
		if !(name != "" && c.Name == name || prefix != "" && strings.HasPrefix(strings.TrimPrefix(c.ID, scheme), prefix)) {
			continue
		}
		if i := slices.IndexFunc(found, func(o refCandidate) bool { return o.ID == c.ID }); i >= 0 {
			// The same id from another record: keep what names it.
			if found[i].Name == "" {
				found[i].Name, found[i].Ended = c.Name, c.Ended
			}
			found[i].Live = found[i].Live && c.Live
			continue
		}
		found = append(found, c)
	}
	switch {
	case len(found) == 1 && found[0].Live && rexErr != nil:
		// Only a listing Rex could not finish names it: a pane it did not
		// list may share the prefix.
		return "", fmt.Errorf("Rex could not list every %s, so %q may name another too (pass the full id): %w", kind, ref, rexErr)
	case len(found) == 1:
		return found[0].ID, nil
	case len(found) > 1:
		names := make([]string, len(found))
		for i, c := range found {
			names[i] = c.ID
			switch {
			case c.Name != "" && c.Ended:
				names[i] += " (" + c.Name + ", ended)"
			case c.Name != "":
				names[i] += " (" + c.Name + ")"
			}
		}
		sort.Strings(names)
		return "", fault.New(fault.Conflict, "%s %q names %d %ss: give more of the id, or the full one", kind, ref, len(found), kind).
			With("reason", "ambiguous_ref").With("kind", string(kind)).With("candidates", names).
			WithHint("pass the full " + string(kind) + " id, or a longer prefix of it")
	case rexErr != nil:
		// Nothing corex recorded matched, and Rex could not say which panes
		// it has: that is the answer, not "no such session".
		return "", rexErr
	}
	what := "an Epic's name"
	next := "corex epic list --include-closed --fields session_id,name"
	if kind == RefBlock {
		what, next = "a consult's name", "corex consult list --include-closed --fields name,block"
	}
	return "", fault.New(fault.NotFound, "no %s is named %q, and no %s id starts with it", kind, ref, kind).With("kind", string(kind)).
		WithHint("name it by its full id, a unique prefix of it, or " + what).WithNext(next)
}

// liveRefs are the ids of kind the Env's Rex server has now: its sessions,
// or the blocks of every one of them.
func (e Env) liveRefs(ctx context.Context, kind RefKind) ([]string, error) {
	sessions, err := e.Rex.ListSessions(ctx)
	if err != nil || kind == RefSession {
		return sessions, err
	}
	var blocks []string
	var errs []error
	for _, s := range sessions {
		bs, err := e.Rex.ListBlocks(ctx, s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, b := range bs {
			blocks = append(blocks, b.ID)
		}
	}
	return blocks, errors.Join(errs...)
}

// recordedRefs are the ids of kind corex's records know, each with its name.
func (e Env) recordedRefs(kind RefKind) ([]refCandidate, error) {
	consults, err := e.Store.Consults()
	if err != nil {
		return nil, err
	}
	var cands []refCandidate
	if kind == RefBlock {
		for _, r := range consults {
			if r.Block != "" {
				cands = append(cands, refCandidate{ID: r.Block, Name: r.Name, Ended: !r.Open()})
			}
		}
		leases, err := e.Store.Leases()
		if err != nil {
			return nil, err
		}
		for _, l := range leases {
			if l.BlockID != "" {
				cands = append(cands, refCandidate{ID: l.BlockID})
			}
		}
		return cands, nil
	}
	epics, err := e.Store.EpicLifecycles()
	if err != nil {
		return nil, err
	}
	for _, l := range epics {
		cands = append(cands, refCandidate{ID: l.SessionID, Name: l.Name, Ended: l.State == store.EpicClosed})
	}
	for _, r := range consults {
		if r.SessionID != "" {
			cands = append(cands, refCandidate{ID: r.SessionID})
		}
	}
	return cands, nil
}
