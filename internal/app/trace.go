package app

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// traceScope decides which of amq trace's evidence a managed trace shows.
// amq trace reads the whole root; an item of its evidence (any object in a
// list, under legs or follow) is shown only when it is scoped to the caller:
//
//   - every message it names (a copy, a reference, a reply, a receipt) is
//     the traced message, which the caller may read, or one the caller may
//     read in its own mailbox (exposed: provenance and its placement now);
//   - it lies in the caller's own mailbox, or in the mailbox of the sender
//     or a recipient of every message it names: a copy of mail the caller
//     may read, nobody else's.
//
// An item that names no mailbox and no message cannot be scoped and is left
// out: the trace fails closed.
type traceScope struct {
	m      managed
	traced located
}

// withheld replaces trace text that the scope cannot vouch for.
const withheld = "withheld: a managed trace shows only evidence scoped to you"

// traceLabels are the fields of trace structure (outside an evidence item)
// that hold a fixed vocabulary or the traced message itself, never text
// about other mail. Every other string there is diagnostic text from amq's
// scan of the whole root (a parse error naming another Epic's file) and is
// withheld.
var traceLabels = map[string]bool{"schema": true, "message_id": true, "status": true, "state": true, "root": true, "root_identity": true, "scope": true}

func (s traceScope) filter(v any) any {
	doc, ok := v.(map[string]any)
	if !ok {
		return s.walk(v, false)
	}
	var rawFollow any
	hasFollow := false
	if f, exists := doc["follow"]; exists && f != nil {
		rawFollow, hasFollow = f, true
		delete(doc, "follow")
	}
	filtered, _ := s.walk(doc, false).(map[string]any)
	if filtered == nil {
		return v
	}
	if hasFollow {
		if f := s.filterFollow(rawFollow); f != nil {
			filtered["follow"] = f
		}
	}
	return filtered
}

// filterFollow scopes amq trace --follow's follow block fail-closed to this
// adapter's local root only:
//   - searched keeps only this adapter's root (never peer or sibling session roots);
//   - recipients are derived from authorized recipients of the traced message
//     matched exclusively against local-root hits (r.root == s.m.root), emitting
//     an identical normalized not_found row whenever no local hit exists so a
//     copy in a sibling session or peer root never alters the output;
//   - status and scope are derived strictly from the kept local recipients;
//   - replies keeps only messages the caller may read at an allowed local
//     destination, and derives reply.status strictly from the kept replies.
func (s traceScope) filterFollow(raw any) map[string]any {
	f, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]any{}
	if id, _ := f["message_id"].(string); id != "" && (id == s.traced.id || id == s.traced.header.ID) {
		out["message_id"] = id
	}
	if sc, _ := f["scope"].(string); sc != "" {
		out["scope"] = "project"
	}
	searched := []any{}
	localSession := ""
	if list, ok := f["searched"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			rRoot, _ := m["root"].(string)
			if rRoot == "" || !sameCanonicalPath(rRoot, s.m.root) {
				continue
			}
			entry := map[string]any{"root": rRoot}
			if sess, ok := m["session"].(string); ok {
				entry["session"] = sess
				localSession = sess
			}
			if st, ok := m["status"].(string); ok && st != "" {
				entry["status"] = st
			}
			searched = append(searched, entry)
		}
	}
	out["searched"] = searched

	// Collect only local-root hits (ignoring both foreign-root hits and
	// upstream's project-wide rootless not_found rows).
	localHits := map[string]map[string]any{}
	if list, ok := f["recipients"].([]any); ok {
		for _, item := range list {
			r, ok := item.(map[string]any)
			if !ok {
				continue
			}
			handle, _ := r["handle"].(string)
			if handle == "" {
				continue
			}
			rRoot, _ := r["root"].(string)
			if rRoot == "" || !sameCanonicalPath(rRoot, s.m.root) {
				continue
			}
			if _, exists := localHits[handle]; !exists {
				localHits[handle] = r
			}
		}
	}

	recipients := []any{}
	foundRecipients := 0
	seen := map[string]bool{}
	for _, handle := range s.traced.header.To {
		if handle == "" || seen[handle] {
			continue
		}
		seen[handle] = true
		if handle != s.m.me() && !s.maySeeParty(handle, s.traced.header) {
			continue
		}
		var entry map[string]any
		if r, ok := localHits[handle]; ok {
			entry = map[string]any{"handle": handle}
			for _, k := range []string{"root", "session", "delivery", "receipt"} {
				if v, ok := r[k].(string); ok {
					entry[k] = v
				}
			}
			if rep, ok := r["reply"].(map[string]any); ok {
				entry["reply"] = s.filterFollowReply(rep)
			}
		} else {
			entry = map[string]any{
				"handle":   handle,
				"session":  localSession,
				"delivery": "not_found",
				"receipt":  "none",
			}
		}
		if followRecipientFound(entry) {
			foundRecipients++
		}
		recipients = append(recipients, entry)
	}
	out["recipients"] = recipients
	switch {
	case len(recipients) == 0 || foundRecipients == 0:
		out["status"] = "not_found"
	case foundRecipients == len(recipients):
		out["status"] = "found"
	default:
		out["status"] = "partial"
	}
	return out
}

func followRecipientFound(entry map[string]any) bool {
	if d, _ := entry["delivery"].(string); d != "" && d != "not_found" && d != "unknown" {
		return true
	}
	if r, _ := entry["receipt"].(string); r != "" && r != "none" && r != "unknown" {
		return true
	}
	return false
}

func (s traceScope) filterFollowReply(rep map[string]any) map[string]any {
	var cleanDest map[string]any
	destAllowed := false
	if dest, ok := rep["destination"].(map[string]any); ok {
		dh, _ := dest["handle"].(string)
		dRoot, _ := dest["root"].(string)
		rootOK := dRoot != "" && sameCanonicalPath(dRoot, s.m.root)
		if !rootOK || dh == "" || (dh != s.m.me() && dh != s.traced.header.From) {
			// Reply evidence sourced from a foreign root or unauthorized
			// destination must not leak through replies, delivery, or receipt.
			return map[string]any{
				"status":  "none",
				"replies": []any{},
			}
		}
		destAllowed = true
		cleanDest = map[string]any{"handle": dh, "root": dRoot}
		if sess, ok := dest["session"].(string); ok {
			cleanDest["session"] = sess
		}
	}
	replies := []any{}
	if list, ok := rep["replies"].([]any); ok {
		for _, item := range list {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id, _ := rm["id"].(string)
			if id == "" {
				continue
			}
			hdr, ok := s.readable(id)
			if !ok {
				continue
			}
			if from, _ := rm["from"].(string); from != "" && from != hdr.From {
				continue
			}
			clean := map[string]any{"id": id}
			for _, k := range []string{"from", "kind"} {
				if v, ok := rm[k].(string); ok && v != "" {
					clean[k] = v
				}
			}
			if destAllowed {
				for _, k := range []string{"delivery", "receipt"} {
					if v, ok := rm[k].(string); ok && v != "" {
						clean[k] = v
					}
				}
			}
			replies = append(replies, clean)
		}
	}
	status := "none"
	if len(replies) > 0 {
		status = "replied"
	}
	out := map[string]any{
		"status":  status,
		"replies": replies,
	}
	if cleanDest != nil {
		out["destination"] = cleanDest
	}
	return out
}

// maySeeParty reports whether the caller may inspect delivery/receipt evidence
// in box's mailbox for message h: always for itself and h's sender (already
// admitted by readable/exposed), and for a recipient in h.To when adapter
// provenance vouches for that recipient or current gateway policy allows
// exchange between the caller and box.
func (s traceScope) maySeeParty(box string, h amq.Header) bool {
	if box == "" || box == s.m.me() || box == h.From {
		return true
	}
	if !slices.Contains(h.To, box) {
		return false
	}
	var ac adapterContext
	h.ContextOf(store.ProvenanceContextKey, &ac)
	if p, ok, _, err := s.m.e.lookupProvenance(h.ID, ac.Token, core.Handle(h.From), h.To); err == nil && ok {
		for _, to := range p.To {
			if string(to.Handle) == box {
				return true
			}
		}
		return false
	}
	links, err := s.m.e.Store.Links()
	if err != nil {
		return false
	}
	meEP, err := s.m.e.gatewayEndpoint(s.m.rec)
	if err != nil {
		return false
	}
	otherEP, err := s.m.e.endpointOf(core.Handle(box))
	if err != nil {
		return false
	}
	op := core.Operation{Kind: core.OpSend}
	return core.CanExchange(meEP, otherEP, op, links).Allow || core.CanExchange(otherEP, meEP, op, links).Allow
}

func sameCanonicalPath(a, b string) bool {
	canon := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}
	return canon(a) == canon(b)
}

// walk scopes v: an evidence item (an object in a list) is kept or dropped
// whole by shows; structure outside items keeps only its labels.
func (s traceScope) walk(v any, inItem bool) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if str, ok := x.(string); ok && !inItem && !traceLabels[k] && str != "" {
				v[k] = withheld
				continue
			}
			v[k] = s.walk(x, inItem)
		}
		return v
	case []any:
		out := []any{}
		for _, x := range v {
			if obj, ok := x.(map[string]any); ok {
				if !s.shows(obj) {
					continue
				}
				x = s.walk(obj, true)
			} else if _, ok := x.(string); ok && !inItem {
				continue // a list of diagnostic text
			}
			out = append(out, x)
		}
		return out
	}
	return v
}

// shows applies the scope to one evidence item.
func (s traceScope) shows(obj map[string]any) bool {
	box, ids := evidenceOf(obj)
	if box == "" && len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		h, ok := s.readable(id)
		if !ok {
			return false
		}
		if box != "" && !s.maySeeParty(box, h) {
			return false // in a mailbox that is not an authorized party of this message
		}
	}
	return box == "" || box == s.m.me() || len(ids) > 0
}

// readable returns the header of message id when the caller may read it:
// the traced message, or one in the caller's own mailbox the gateway shows
// it (exposed: provenance and its placement now).
func (s traceScope) readable(id string) (amq.Header, bool) {
	if id == s.traced.id || id == s.traced.header.ID {
		return s.traced.header, true
	}
	msg, ok, err := s.m.e.findMessage(s.m.rec.Handle, id)
	if err != nil || !ok || s.m.e.exposed(s.m.rec.Handle, msg) != nil {
		return amq.Header{}, false
	}
	return msg.header, true
}

// evidenceOf names the mailbox an evidence item lies in and the messages it
// names. The keys are amq trace's (schema amq/trace/v1): agent and path
// ("agents/<h>/..."), follow's handle, a message's or reply's id, a
// relation's message_id, a receipt's msg_id.
func evidenceOf(obj map[string]any) (box string, ids []string) {
	str := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }
	box = str(obj, "agent")
	if box == "" {
		box = str(obj, "handle")
	}
	if p := str(obj, "path"); strings.HasPrefix(p, "agents/") {
		parts := strings.Split(p, "/")
		if box == "" && len(parts) > 1 {
			box = parts[1]
		}
		if len(parts) > 3 {
			switch parts[2] {
			case "inbox", "outbox", "dlq", "receipts":
				id, _, _ := strings.Cut(strings.TrimSuffix(strings.TrimSuffix(parts[len(parts)-1], ".md"), ".json"), "__")
				ids = append(ids, id)
			}
		}
	}
	if id := str(obj, "id"); id != "" {
		ids = append(ids, id)
	}
	for _, k := range []string{"message", "relation", "receipt"} {
		if sub, ok := obj[k].(map[string]any); ok {
			for _, ik := range []string{"id", "message_id", "msg_id"} {
				if id := str(sub, ik); id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	return box, ids
}

// renderTrace writes a scoped trace for a reader: per leg, its status and
// the evidence left, by path or relation.
func renderTrace(w io.Writer, doc any) error {
	d, _ := doc.(map[string]any)
	fmt.Fprintf(w, "Trace %v: %v\n", d["message_id"], d["status"])
	legs, _ := d["legs"].(map[string]any)
	names := make([]string, 0, len(legs))
	for k := range legs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		leg, _ := legs[k].(map[string]any)
		ev, _ := leg["evidence"].([]any)
		fmt.Fprintf(w, "  %-12s %v (%d)\n", k, leg["status"], len(ev))
		for _, x := range ev {
			obj, _ := x.(map[string]any)
			line, _ := obj["path"].(string)
			if rel, ok := obj["relation"].(map[string]any); ok {
				line = fmt.Sprintf("%v %v", rel["relation"], rel["message_id"])
			}
			fmt.Fprintf(w, "    - %s\n", line)
		}
	}
	if f, ok := d["follow"].(map[string]any); ok {
		rs, _ := f["recipients"].([]any)
		for _, x := range rs {
			r, _ := x.(map[string]any)
			replySummary := ""
			if rep, ok := r["reply"].(map[string]any); ok {
				if replies, _ := rep["replies"].([]any); len(replies) > 0 {
					replySummary = fmt.Sprintf(", replies %d", len(replies))
				}
			}
			fmt.Fprintf(w, "  follow       %v: delivery %v, receipt %v%s\n", r["handle"], r["delivery"], r["receipt"], replySummary)
		}
	}
	return nil
}
