package app

import (
	"context"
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
// command runs, so nothing below it ever sees a reference.

// RefKind is what a reference names.
type RefKind string

const (
	RefSession RefKind = "session"
	RefBlock   RefKind = "block"
)

// MinRefPrefix is the shortest uuid prefix a reference may be: a shorter
// one is a name only.
const MinRefPrefix = 4

// refCandidate is one id a reference may name, with the name it goes by
// ("" for none), and whether what it names has ended (a closed Epic or
// consult).
type refCandidate struct {
	ID, Name string
	Ended    bool
}

// ResolveRef is the full id ref names among the sessions (RefSession) or
// blocks (RefBlock) the records know: for a session, every Epic's (its
// lifecycle, closed ones included), every consult's host, and, for a
// prefix, every session of the Env's Rex server; for a block, every
// consult's tab and every agent's leased pane. An exact name wins over a
// prefix, and among the Epics or consults of one name the one still open
// wins over those that ended (names are reused); a prefix (prefix: the uuid part, without the scheme) counts from
// MinRefPrefix characters. More than one id matching is a conflict naming
// each (reason ambiguous_ref, details.candidates); none is not_found.
func (e Env) ResolveRef(ctx context.Context, kind RefKind, ref, prefix string) (string, error) {
	cands, err := e.recordedRefs(kind)
	if err != nil {
		return "", err
	}
	found := matchRefs(cands, func(c refCandidate) bool { return c.Name != "" && c.Name == ref })
	if open := matchRefs(found, func(c refCandidate) bool { return !c.Ended }); len(found) > 1 && len(open) == 1 {
		found = open
	}
	var rexErr error
	if len(found) == 0 && len(prefix) >= MinRefPrefix {
		if kind == RefSession {
			// Only a prefix asks Rex: a name is a record's.
			var live []string
			live, rexErr = e.Rex.ListSessions(ctx)
			for _, id := range live {
				cands = append(cands, refCandidate{ID: id})
			}
		}
		found = matchRefs(cands, func(c refCandidate) bool {
			return strings.HasPrefix(strings.TrimPrefix(c.ID, string(kind)+":"), prefix)
		})
	}
	switch {
	case len(found) == 1:
		return found[0].ID, nil
	case len(found) > 1:
		names := make([]string, len(found))
		for i, c := range found {
			names[i] = c.ID
			if c.Name != "" {
				names[i] += " (" + c.Name + ")"
			}
		}
		sort.Strings(names)
		return "", fault.New(fault.Conflict, "%s %q names %d %ss: give more of the id, or the full one", kind, ref, len(found), kind).
			With("reason", "ambiguous_ref").With("kind", string(kind)).With("candidates", names).
			WithHint("pass the full " + string(kind) + " id, or a longer prefix of it")
	case rexErr != nil:
		// Nothing the records know matched, and Rex could not say which
		// sessions it has: that is the answer, not "no such session".
		return "", rexErr
	}
	what := "an Epic's name"
	next := "corex epic list --include-closed --fields session_id,name"
	if kind == RefBlock {
		what, next = "a consult's name", "corex consult list --include-closed --fields name,block"
	}
	msg := fmt.Sprintf("no %s is named %q, and no %s id starts with it", kind, ref, kind)
	if len(prefix) > 0 && len(prefix) < MinRefPrefix {
		msg = fmt.Sprintf("no %s is named %q; a prefix of a %s id needs at least %d characters", kind, ref, kind, MinRefPrefix)
	}
	return "", fault.New(fault.NotFound, "%s", msg).With("kind", string(kind)).
		WithHint("name it by its full id, a unique prefix of it, or " + what).WithNext(next)
}

// matchRefs are the candidates keep admits, one per id.
func matchRefs(cands []refCandidate, keep func(refCandidate) bool) []refCandidate {
	var out []refCandidate
	for _, c := range cands {
		if keep(c) && !slices.ContainsFunc(out, func(o refCandidate) bool { return o.ID == c.ID }) {
			out = append(out, c)
		}
	}
	return out
}

// recordedRefs are the ids of kind the records know, each with its name.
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
