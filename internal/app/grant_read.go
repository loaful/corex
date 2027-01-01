package app

import (
	"fmt"
	"os"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// GrantRead is an Epic's grant as `epic grant` returns it: the head of its
// revision chain, every link checked again now, and the head's contract
// checked against its digest now.
//
// Asked, RelayedBy, RelayedRole, and RelayedAt are the opening's (revision
// 1, grant.json); Words and Releases are the head's (the opening's words,
// or the head proposal's). Contract is the contract the lead runs: for a
// later revision its own snapshot, never the path it was read from. Proposal
// is the head's amendment record and Approval its approval, kept apart:
// Approval is nil for revision 1 and for a revision the control plane
// amended in one phase. Authority needs ChainOK and, for a contract,
// ContractSHA256OK.
type GrantRead struct {
	SessionID      string          `json:"session_id"`
	Revision       int             `json:"revision"`
	GrantPath      string          `json:"grant_path"`
	GrantSHA256    string          `json:"grant_sha256"`
	Asked          string          `json:"asked"`
	RelayedBy      core.Handle     `json:"relayed_by"`
	RelayedRole    string          `json:"relayed_role,omitempty"`
	RelayedAt      time.Time       `json:"relayed_at"`
	Words          string          `json:"words"`
	Releases       []store.Release `json:"releases"`
	Contract       *string         `json:"contract"`
	ContractSHA256 *string         `json:"contract_sha256"`
	// ContractSHA256OK says the contract file has the digest its revision
	// recorded, checked now; false with ContractNote words_only when the
	// grant has no contract, and drift when the file changed or cannot be
	// read. ContractDetail says what was found.
	ContractSHA256OK bool                 `json:"contract_sha256_ok"`
	ContractNote     string               `json:"contract_note,omitempty"`
	ContractDetail   string               `json:"contract_detail,omitempty"`
	Proposal         *store.Amendment     `json:"proposal"`
	Approval         *store.Approval      `json:"approval"`
	Chain            []store.RevisionLink `json:"chain"`
	ChainOK          bool                 `json:"chain_ok"`
	Markdown         string               `json:"markdown"`
}

// HeadGrant is what closing an Epic needs of its grant: what it is and whether
// it holds, as GrantRead has them.
type HeadGrant struct {
	Revision         int             `json:"revision"`
	GrantSHA256      string          `json:"grant_sha256"`
	Asked            string          `json:"asked"`
	Contract         *string         `json:"contract"`
	ContractSHA256OK bool            `json:"contract_sha256_ok"`
	ContractNote     string          `json:"contract_note,omitempty"`
	ContractDetail   string          `json:"contract_detail,omitempty"`
	Releases         []store.Release `json:"releases"`
	ChainOK          bool            `json:"chain_ok"`
}

// WithGrant sets v's Grant, checked now; a session with none keeps none.
func (e Env) WithGrant(v *SessionView) error {
	chain, ok, err := e.Store.GrantChain(v.Session.SessionID)
	if err != nil || !ok {
		return err
	}
	g := e.grantRead(chain)
	v.Grant = &HeadGrant{Revision: g.Revision, GrantSHA256: g.GrantSHA256, Asked: g.Asked, Contract: g.Contract, ContractSHA256OK: g.ContractSHA256OK,
		ContractNote: g.ContractNote, ContractDetail: g.ContractDetail, Releases: g.Releases, ChainOK: g.ChainOK}
	return nil
}

// Notes on a grant's contract (GrantRead.ContractNote).
const (
	ContractWordsOnly = "words_only"
	ContractDrift     = "drift"
)

// ReadGrant returns the grant of session (the caller's own when ""), for
// the agent in loc: the lead of that session (sessionLead),
// or a personal agent linked to it (core.LinkMatchesPersonal). Nothing is
// written.
func (e Env) ReadGrant(loc Location, session string) (GrantRead, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return GrantRead{}, err
	}
	if !ok || !rec.Live() || !placed(rec) {
		return GrantRead{}, fault.New(fault.NoIdentity, "no AMQ identity in a Rex session for this block (%s)", loc.Block)
	}
	if session == "" {
		session = rec.SessionID
	}
	if err := e.mayReadGrant(rec, session); err != nil {
		return GrantRead{}, err
	}
	return e.readGrant(session)
}

// ReadGrantAsOperator returns the grant of session for the Operator
// (ResolveOperator): a personal agent only for an Epic linked to it.
func (e Env) ReadGrantAsOperator(getenv func(string) string, session string) (GrantRead, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return GrantRead{}, err
	}
	if op.Personal() {
		if err := e.mayReadGrant(*op.Agent, session); err != nil {
			return GrantRead{}, err
		}
	} else if err := e.authorizeEpic(op, CapEpicRead, session); err != nil {
		return GrantRead{}, err
	}
	return e.readGrant(session)
}

// readGrant is session's grant, its chain and its head's contract checked
// again now.
func (e Env) readGrant(session string) (GrantRead, error) {
	chain, err := e.grantChain(session)
	if err != nil {
		return GrantRead{}, err
	}
	return e.grantRead(chain), nil
}

// grantRead is chain as GrantRead.
func (e Env) grantRead(chain store.GrantChain) GrantRead {
	g, head := chain.Opening, chain.Head()
	out := GrantRead{SessionID: chain.SessionID, Revision: head.Revision, GrantPath: e.Paths.RevisionMarkdownPath(chain.SessionID, head.Revision),
		GrantSHA256: head.SHA256, Asked: g.Asked, RelayedBy: g.RelayedBy, RelayedRole: g.RelayedRole, RelayedAt: g.RelayedAt,
		Words: wordsOf(chain, head.Revision), Releases: []store.Release{}, Chain: chain.Links, ChainOK: chain.OK}
	if head.Revision == 1 {
		out.Markdown = g.Markdown()
	} else if rec := head.Rec; rec != nil {
		p := rec.Proposal
		out.Proposal, out.Approval, out.Releases = &p, rec.Approval, p.Releases
		if b, err := os.ReadFile(out.GrantPath); err == nil {
			out.Markdown = string(b)
		} else {
			out.Markdown = rec.Markdown()
		}
	}
	if path, sum := contractOf(chain, head.Revision); path != "" {
		out.Contract = &path
		if sum != "" {
			out.ContractSHA256 = &sum
		}
	}
	out.ContractSHA256OK, out.ContractNote, out.ContractDetail = contractCheck(ptrOr(out.Contract), ptrOr(out.ContractSHA256))
	return out
}

// contractCheck reads the contract at path now and checks it against the
// digest sum its revision recorded: ok only when both are there and agree.
func contractCheck(path, sum string) (ok bool, note, detail string) {
	switch {
	case path == "":
		return false, ContractWordsOnly, "the grant names no contract: the user's words are the whole grant"
	case sum == "":
		return false, ContractDrift, "the grant recorded no digest of its contract"
	}
	b, err := os.ReadFile(path)
	switch {
	case err != nil:
		return false, ContractDrift, fmt.Sprintf("the contract cannot be read: %v", err)
	case store.ContractDigest(b) != sum:
		return false, ContractDrift, "the contract changed since its revision was notarized"
	}
	return true, "", ""
}

// mayReadGrant allows the lead of session (sessionLead) and a
// personal agent linked to it.
func (e Env) mayReadGrant(rec agent, session string) error {
	if session == rec.SessionID {
		member, err := e.epicMember(rec)
		if err != nil {
			return err
		}
		if member {
			return nil
		}
		return refusal(fault.PermissionDenied, "refused", "only an Epic's own agents, or a personal agent linked to it, read its grant, and %s is %s", rec.Handle, whoIs(rec))
	}
	if !core.IsPersonal(rec.Role) {
		return refusal(fault.PermissionDenied, "refused", "only a personal agent reads the grant of another session, and %s is %q", rec.Handle, rec.Role)
	}
	if ok, err := e.personalLinked(rec, session); err != nil || ok {
		return err
	}
	return refused(fmt.Sprintf("%s reading the grant of %s", rec.Handle, session), core.Decision{Reason: core.ReasonNotLinked})
}
