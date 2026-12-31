package store

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// The gateway's state lives in the AMQ root's extension area, which amq
// cleanup leaves alone (amq docs/adr-layer-extensions.md):
//
//   - links/<personal>__<epic>.json or links/hub_<hub>__<epic>.json: a link
//     the user made (core.Link). Every decision reads the directory, so link
//     and unlink take effect at once, for wakers and hooks already running.
//   - provenance/<msg_id>.json: who sent a message, from where, to whom, as
//     what (Provenance), written by the adapter when it sends.
//     provenance/pending/<token>.json is the same record before amq gave the
//     message its id, paired with provenance/pending/<token>.id once bound to
//     one concrete message id.
//   - quarantine/<handle>/<msg_id>.md: a message the gateway took out of
//     handle's inbox undelivered, and <msg_id>.json why.
//   - notifications/: hub notify's dedup records (notify.go).

// Extensions is the adapter's directory in the AMQ root's extension area.
func (p Paths) Extensions() string {
	return filepath.Join(p.Root(), "extensions", "corex")
}

func (p Paths) links() string      { return filepath.Join(p.Extensions(), "links") }
func (p Paths) provenance() string { return filepath.Join(p.Extensions(), "provenance") }
func (p Paths) quarantine() string { return filepath.Join(p.Extensions(), "quarantine") }

func sessionKey(k core.SessionKey) string { return fileKey(k.Server + "|" + k.SessionID) }

// linkPath is where l is kept: links/hub_<sha256(hub)[:16]>__<epic>.json for
// a Hub's link, links/<personal>__<epic>.json for a session-keyed one.
func (s Store) linkPath(l core.Link) string {
	owner := sessionKey(l.Personal)
	if l.Hub != "" {
		sum := sha256.Sum256([]byte(l.Hub))
		owner = "hub_" + hex.EncodeToString(sum[:])[:16]
	}
	return filepath.Join(s.P.links(), owner+"__"+sessionKey(l.Epic)+".json")
}

// PutLink records l. Linking twice is linking once: a grant already
// recorded keeps who made it and its preferred personal agent.
func (s Store) PutLink(l core.Link) error {
	if (l.Hub == "" && l.Personal.SessionID == "") || l.Epic.SessionID == "" {
		return errors.New("a link needs its Hub or personal session, and its Epic")
	}
	if err := os.MkdirAll(s.P.links(), 0o700); err != nil {
		return err
	}
	path := s.linkPath(l)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeJSON(path, l)
}

// UpdateLink writes l over the recorded link of the same grant, which must
// exist: one unlinked meanwhile stays so. The caller holds LockEpicLifecycle.
func (s Store) UpdateLink(l core.Link) error {
	path := s.linkPath(l)
	if _, err := os.Stat(path); err != nil {
		return err
	}
	return writeJSON(path, l)
}

// DeleteLink removes l; existed is false when there was none.
func (s Store) DeleteLink(l core.Link) (existed bool, err error) {
	err = os.Remove(s.linkPath(l))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Links lists every link. An unreadable one is an error: a decision made
// without it could refuse what the user allowed, or the reverse.
func (s Store) Links() ([]core.Link, error) {
	entries, err := os.ReadDir(s.P.links())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []core.Link
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.P.links(), e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			// The link was removed between the listing and the read: it is
			// no link now.
			continue
		}
		if err != nil {
			return nil, err
		}
		var l core.Link
		if err := json.Unmarshal(b, &l); err != nil {
			return nil, fmt.Errorf("decode link %s: %w", e.Name(), err)
		}
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b core.Link) int { return cmp.Compare(sessionKey(a.Epic), sessionKey(b.Epic)) })
	return out, nil
}

// Provenance is a message as the adapter sent it: the sender and each
// recipient where they were at sending, and what it was sent as. It is
// written once and never changed: a later move of either side does not
// reclassify the message.
type Provenance struct {
	ID               string      `json:"id,omitempty"`
	Token            string      `json:"token,omitempty"`
	ContentSHA256    string      `json:"content_sha256,omitempty"`
	Op               core.OpKind `json:"op"`
	ControlRequestID string      `json:"control_request_id,omitempty"`
	System           bool        `json:"system,omitempty"`
	Hub              core.HubKey `json:"hub,omitempty"`
	// Source is a system notify's principal (core.NotifySource); omitted
	// for every other message and for a notify recorded before it existed.
	Source        core.NotifySource `json:"source,omitempty"`
	HasFollowUp   bool              `json:"has_follow_up,omitempty"`
	HasNewsWithin bool              `json:"has_news_within,omitempty"`
	SenderPID     int               `json:"sender_pid,omitempty"`
	From          core.Endpoint     `json:"from"`
	To            []core.Endpoint   `json:"to"`
	At            time.Time         `json:"at"`
}

// PendingContentDigest computes the SHA-256 hex digest binding a pending
// provenance record to its send-time subject, thread, and canonical body.
func PendingContentDigest(subject, thread string, body []byte) string {
	h := sha256.New()
	writePart := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	writePart([]byte(strings.TrimSpace(subject)))
	writePart([]byte(strings.TrimSpace(thread)))
	if len(body) > 0 && body[len(body)-1] != '\n' {
		writePart(append(bytes.Clone(body), '\n'))
	} else {
		writePart(body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Operation is the message as the gateway decides on it, addressed to
// recipient h as it was at sending (nil when h was not a recipient).
func (p Provenance) Operation(h core.Handle) core.Operation {
	op := core.Operation{Kind: p.Op, ControlRequestID: p.ControlRequestID, System: p.System, Hub: p.Hub}
	for i := range p.To {
		if p.To[i].Handle == h {
			to := p.To[i]
			op.Addressed = &to
		}
	}
	return op
}

// ProvenanceContextKey is the key of the adapter's object in a message's
// context (the header's "context"), which carries the pending token.
const ProvenanceContextKey = "corex"

type pendingBinding struct {
	Token string `json:"token"`
	ID    string `json:"id"`
}

func (s Store) provenancePath(id string) string {
	return filepath.Join(s.P.provenance(), fileKey(id)+".json")
}

func (s Store) pendingPath(token string) string {
	return filepath.Join(s.P.provenance(), "pending", fileKey(token)+".json")
}

func (s Store) pendingBindPath(token string) string {
	return filepath.Join(s.P.provenance(), "pending", fileKey(token)+".id")
}

// PendProvenance records p under its token before the send, so an arrival
// checked before the send returns finds it.
func (s Store) PendProvenance(p Provenance) error {
	if p.Token == "" {
		return errors.New("pending provenance needs a token")
	}
	if err := writeJSON(s.pendingPath(p.Token), p); err != nil {
		return err
	}
	if err := os.Remove(s.pendingBindPath(p.Token)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// BindPendingProvenance write-once binds an existing pending provenance record
// for token to message id via compare-and-set hardlink. It is idempotent when
// already bound to id, refuses to overwrite a binding to another id, and is a
// no-op when the pending record has already been removed.
func (s Store) BindPendingProvenance(token, id string) error {
	if token == "" || id == "" {
		return errors.New("binding pending provenance needs token and message id")
	}
	p, ok, err := readProvenance(s.pendingPath(token))
	if err != nil || !ok {
		return err
	}
	if p.Token != token {
		return fmt.Errorf("pending provenance token mismatch for %s", fileKey(token))
	}
	boundID, stillPending, err := s.claimPendingBinding(p, token, id)
	if err != nil || !stillPending {
		return err
	}
	if boundID != id {
		return fmt.Errorf("pending provenance for %s is already bound to %s, cannot rebind to %s", fileKey(token), boundID, id)
	}
	return nil
}

// HasPendingProvenance reports whether an active pending provenance record
// exists for token, letting callers avoid reading message bodies when no
// pending record is in flight.
func (s Store) HasPendingProvenance(token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	_, err := os.Stat(s.pendingPath(token))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// CommittedProvenance returns the committed, id-bound provenance record for id
// (provenance/<id>.json with p.ID == id), without inspecting pending records.
func (s Store) CommittedProvenance(id string) (Provenance, bool, error) {
	if id == "" {
		return Provenance{}, false, nil
	}
	p, ok, err := readProvenance(s.provenancePath(id))
	if err != nil {
		return Provenance{}, false, err
	}
	if ok && p.ID == id {
		return p, true, nil
	}
	return Provenance{}, false, nil
}

// CommitProvenance records p under the id amq gave the message and drops
// its pending copy and message-id binding.
func (s Store) CommitProvenance(p Provenance) error {
	if p.ID == "" {
		return errors.New("provenance needs the message id")
	}
	if p.Token != "" {
		// Bind pending/<token> to p.ID before writing committed provenance or
		// removing the pending copy so a failure in either step cannot leave
		// the pending token unbound and open to forged copies.
		_ = s.BindPendingProvenance(p.Token, p.ID)
	}
	if err := writeJSON(s.provenancePath(p.ID), p); err != nil {
		return err
	}
	if p.Token != "" {
		if err := os.Remove(s.pendingPath(p.Token)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Remove(s.pendingBindPath(p.Token)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ProvenanceOf finds the provenance of message id, or of the pending token
// its header carries. A pending record binds to at most one concrete message id
// for its sender and recipients, so a forged copy with a distinct id cannot
// reuse an in-flight token. ok is false when the adapter did not send the
// message.
func (s Store) ProvenanceOf(id, token string, from core.Handle, to []string) (Provenance, bool, error) {
	p, ok, _, err := s.LookupProvenance(id, token, from, to)
	return p, ok, err
}

// LookupProvenance is ProvenanceOf, additionally reporting committed: true
// only when the record came from the id-bound committed provenance file for id
// (provenance/<id>.json with p.ID == id), and false when only a pending token
// record matched. A pending record never matches an empty id or a second
// distinct id once bound.
func (s Store) LookupProvenance(id, token string, from core.Handle, to []string) (p Provenance, ok, committed bool, err error) {
	return s.lookupProvenance(id, token, from, to, "", false, true)
}

// LookupProvenanceForMessage is LookupProvenance with pending send-time
// content-digest enforcement and explicit claim control. When the pending
// record stores a ContentSHA256, contentSHA256 must match it before any
// pending match or id claim succeeds. Callers on read-only paths pass
// claim=false so lookups never mutate pending/<token>.id as a side effect.
func (s Store) LookupProvenanceForMessage(id, token string, from core.Handle, to []string, contentSHA256 string, claim bool) (p Provenance, ok, committed bool, err error) {
	return s.lookupProvenance(id, token, from, to, contentSHA256, true, claim)
}

func (s Store) lookupProvenance(id, token string, from core.Handle, to []string, contentSHA256 string, requireContent, claim bool) (p Provenance, ok, committed bool, err error) {
	if p, ok, err = s.CommittedProvenance(id); err != nil || ok {
		return p, ok, ok, err
	}
	if id == "" || token == "" {
		return Provenance{}, false, false, nil
	}
	p, ok, _, err = s.lookupPending(id, token, from, to, contentSHA256, requireContent, claim)
	if err != nil {
		return Provenance{}, false, false, err
	}
	if ok {
		return p, true, false, nil
	}
	if cp, cok, cerr := s.CommittedProvenance(id); cerr != nil || cok {
		return cp, cok, cok, cerr
	}
	return Provenance{}, false, false, nil
}

// PendingProvenanceOf looks up an in-flight pending provenance record matching
// message id, token, sender from, recipients to, and (when recorded on the
// pending provenance) contentSHA256. It is read-only (never claims an unbound
// token) and never falls back to a settled record, so historical sends cannot
// be replayed once CommitProvenance has completed.
func (s Store) PendingProvenanceOf(id, token string, from core.Handle, to []string, contentSHA256 string) (Provenance, bool, error) {
	p, ok, _, err := s.lookupPending(id, token, from, to, contentSHA256, true, false)
	return p, ok, err
}

func (s Store) lookupPending(id, token string, from core.Handle, to []string, contentSHA256 string, requireContent, claim bool) (p Provenance, ok, stillPending bool, err error) {
	if id == "" || token == "" {
		return Provenance{}, false, false, nil
	}
	p, ok, err = readProvenance(s.pendingPath(token))
	if err != nil {
		return Provenance{}, false, false, err
	}
	if !ok {
		return Provenance{}, false, false, nil
	}
	if p.Token != token || p.From.Handle != from || !sameRecipients(p.To, to) {
		return Provenance{}, false, true, nil
	}
	if requireContent && p.ContentSHA256 != "" && contentSHA256 != p.ContentSHA256 {
		return Provenance{}, false, true, nil
	}
	if !claim {
		boundID, bound, alive, err := s.readPendingBoundID(p, token)
		if err != nil {
			return Provenance{}, false, false, err
		}
		if !alive {
			return Provenance{}, false, false, nil
		}
		if bound {
			if boundID != id {
				return Provenance{}, false, true, nil
			}
			p.ID = boundID
		}
		return p, true, true, nil
	}
	boundID, alive, err := s.claimPendingBinding(p, token, id)
	if err != nil {
		return Provenance{}, false, false, err
	}
	if !alive || boundID != id {
		return Provenance{}, false, alive, nil
	}
	p.ID = boundID
	return p, true, true, nil
}

func (s Store) readPendingBoundID(p Provenance, token string) (boundID string, bound, stillPending bool, err error) {
	if p.ID != "" {
		if _, serr := os.Stat(s.pendingPath(token)); errors.Is(serr, fs.ErrNotExist) {
			return "", false, false, nil
		} else if serr != nil {
			return "", false, false, serr
		}
		return p.ID, true, true, nil
	}
	b, ok, err := readPendingBinding(s.pendingBindPath(token))
	if err != nil {
		return "", false, false, err
	}
	if _, serr := os.Stat(s.pendingPath(token)); errors.Is(serr, fs.ErrNotExist) {
		return "", false, false, nil
	} else if serr != nil {
		return "", false, false, serr
	}
	if !ok {
		return "", false, true, nil
	}
	if b.Token != token {
		return "", true, true, nil
	}
	return b.ID, true, true, nil
}

// claimPendingBinding returns the single message id bound to pending token,
// atomically claiming it for id via hardlink if still unbound. Every positive
// answer re-verifies pending/<token>.json still exists so a delayed reader
// racing past CommitProvenance's removal cannot bind a forged id.
func (s Store) claimPendingBinding(p Provenance, token, id string) (boundID string, stillPending bool, err error) {
	if p.ID != "" {
		if _, serr := os.Stat(s.pendingPath(token)); errors.Is(serr, fs.ErrNotExist) {
			return "", false, nil
		} else if serr != nil {
			return "", false, serr
		}
		return p.ID, true, nil
	}
	bindPath := s.pendingBindPath(token)
	b, ok, err := readPendingBinding(bindPath)
	if err != nil {
		return "", false, err
	}
	if ok {
		if _, serr := os.Stat(s.pendingPath(token)); errors.Is(serr, fs.ErrNotExist) {
			return "", false, nil
		} else if serr != nil {
			return "", false, serr
		}
		if b.Token != token {
			return "", true, nil
		}
		return b.ID, true, nil
	}
	dir := filepath.Dir(bindPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, err
	}
	data, err := json.Marshal(pendingBinding{Token: token, ID: id})
	if err != nil {
		return "", false, err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".bind-*")
	if err != nil {
		return "", false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", false, err
	}
	if err := fsutil.Sync(tmp); err != nil {
		tmp.Close()
		return "", false, err
	}
	if err := tmp.Close(); err != nil {
		return "", false, err
	}
	err = os.Link(tmpName, bindPath)
	if err == nil {
		if _, serr := os.Stat(s.pendingPath(token)); errors.Is(serr, fs.ErrNotExist) {
			_ = os.Remove(bindPath)
			return "", false, nil
		} else if serr != nil {
			return "", false, serr
		}
		return id, true, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return "", false, err
	}
	b, ok, rerr := readPendingBinding(bindPath)
	if rerr != nil {
		return "", false, rerr
	}
	if !ok {
		return "", false, nil
	}
	if _, serr := os.Stat(s.pendingPath(token)); errors.Is(serr, fs.ErrNotExist) {
		return "", false, nil
	} else if serr != nil {
		return "", false, serr
	}
	if b.Token != token {
		return "", true, nil
	}
	return b.ID, true, nil
}

func readPendingBinding(path string) (pendingBinding, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return pendingBinding{}, false, nil
	}
	if err != nil {
		return pendingBinding{}, false, err
	}
	var bind pendingBinding
	if err := json.Unmarshal(b, &bind); err != nil {
		return pendingBinding{}, false, fmt.Errorf("decode %s: %w", path, err)
	}
	if bind.ID == "" {
		return pendingBinding{}, false, fmt.Errorf("decode %s: empty bound message id", path)
	}
	return bind, true, nil
}

func sameRecipients(eps []core.Endpoint, to []string) bool {
	if len(eps) != len(to) {
		return false
	}
	want := make(map[core.Handle]int, len(eps))
	for _, e := range eps {
		want[e.Handle]++
	}
	for _, h := range to {
		k := core.Handle(h)
		if want[k] == 0 {
			return false
		}
		want[k]--
	}
	return true
}

func readProvenance(path string) (Provenance, bool, error) {
	var p Provenance
	ok, err := readJSON(path, &p)
	if err != nil || !ok {
		return Provenance{}, false, err
	}
	return p, true, nil
}

// Quarantined is why a message was taken out of an inbox.
type Quarantined struct {
	ID       string        `json:"id"`
	Handle   core.Handle   `json:"handle"`
	From     core.Endpoint `json:"from"`
	To       core.Endpoint `json:"to"`
	Decision core.Decision `json:"decision"`
	At       time.Time     `json:"at"`
}

func (s Store) quarantineDir(h core.Handle) string {
	return filepath.Join(s.P.quarantine(), fileKey(string(h)))
}

// Quarantine moves the message at src (an inbox file of q.Handle) into the
// quarantine with q beside it. moved is false when src was gone: another
// reader drained or quarantined it first. No receipt is written: the
// recipient never consumed the message.
func (s Store) Quarantine(src string, q Quarantined) (moved bool, err error) {
	// The reason first: a crash between the two leaves a reason for a
	// message still in the inbox, which the next check quarantines again.
	if err := s.PrepareQuarantine(q); err != nil {
		return false, err
	}
	return s.MoveToQuarantine(src, q)
}

// PrepareQuarantine writes q's reason (the durable, slow half of
// Quarantine), so the move that follows can be made quickly under a lock. A
// reason for a message that is then kept is for nothing and is dropped
// (DropQuarantineReason); one left by a crash names a message still in the
// inbox, which the next check judges again.
func (s Store) PrepareQuarantine(q Quarantined) error {
	dir := s.quarantineDir(q.Handle)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, fileKey(q.ID)+".json"), q)
}

// DropQuarantineReason removes a prepared reason whose message was kept.
func (s Store) DropQuarantineReason(h core.Handle, id string) error {
	err := os.Remove(filepath.Join(s.quarantineDir(h), fileKey(id)+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// MoveToQuarantine moves src into the quarantine beside its prepared
// reason; moved is false when src was gone.
func (s Store) MoveToQuarantine(src string, q Quarantined) (moved bool, err error) {
	dir := s.quarantineDir(q.Handle)
	dst := filepath.Join(dir, fileKey(q.ID)+".md")
	err = os.Rename(src, dst)
	if errors.Is(err, fs.ErrNotExist) {
		// Drained by its agent: the reason is for nothing. Quarantined by a
		// concurrent check: the reason (the same decision) is that one's.
		if _, serr := os.Stat(dst); errors.Is(serr, fs.ErrNotExist) {
			_ = os.Remove(filepath.Join(dir, fileKey(q.ID)+".json"))
		}
		return false, nil
	}
	return err == nil, err
}

// QuarantinedIDs lists the messages quarantined from h's inbox, sorted.
func (s Store) QuarantinedIDs(h core.Handle) ([]string, error) {
	entries, err := os.ReadDir(s.quarantineDir(h))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".md"); ok && e.Type().IsRegular() {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// QuarantinedMessagePath is the path of quarantined message id for h.
func (s Store) QuarantinedMessagePath(h core.Handle, id string) string {
	return filepath.Join(s.quarantineDir(h), fileKey(id)+".md")
}

// QuarantineReason reads why message id left h's inbox.
func (s Store) QuarantineReason(h core.Handle, id string) (Quarantined, error) {
	var q Quarantined
	b, err := os.ReadFile(filepath.Join(s.quarantineDir(h), fileKey(id)+".json"))
	if err != nil {
		return q, err
	}
	return q, json.Unmarshal(b, &q)
}

// LockConsume serialises the managed commands that take mail out of h's
// inbox, so two of them never both report one message.
func (s Store) LockConsume(ctx context.Context, h core.Handle) (func(), error) {
	return fsutil.Flock(ctx, filepath.Join(s.P.ledgers(), "."+fileKey(string(h))+".consume.lock"))
}
