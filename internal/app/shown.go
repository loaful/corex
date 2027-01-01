package app

import (
	"encoding/json/jsontext"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// Records of the state directory are shared by processes of two versions
// (internal/store/unknown.go), so they keep the member names they were first
// written under: a project is `desk` there. What a command prints says
// project. The types here are those records as printed, each made in one place
// from the record it shows.

// ShownLink is a core.Link as a command prints it. The two differ in their
// member names alone, so the compiler holds them to the same fields.
type ShownLink struct {
	Hub               core.HubKey     `json:"hub,omitempty"`
	Personal          core.SessionKey `json:"personal"`
	Project           string          `json:"project,omitempty"`
	PreferredPersonal core.Handle     `json:"preferred_personal,omitempty"`
	Seat              core.Seat       `json:"seat,omitempty"`
	Epic              core.SessionKey `json:"epic"`
	CreatedBy         core.Handle     `json:"created_by,omitempty"`
	CreatedAt         time.Time       `json:"created_at,omitzero"`
	OwnedAt           time.Time       `json:"owned_at,omitzero"`
	OwnerRev          int64           `json:"owner_rev,omitempty"`
	Unknown           jsontext.Value  `json:"-"`
}

// showLinks is links as printed; nil for none.
func showLinks(links []core.Link) []ShownLink {
	var out []ShownLink
	for _, l := range links {
		out = append(out, ShownLink(l))
	}
	return out
}

// ShownLifecycle is a store.EpicLifecycle as a command prints it: with the
// project's name for what the record calls a desk, and without what this corex
// does not know, which the record alone keeps.
type ShownLifecycle struct {
	SessionID            string               `json:"session_id"`
	Server               string               `json:"server,omitempty"`
	Hub                  core.HubKey          `json:"hub,omitempty"`
	Name                 string               `json:"name,omitempty"`
	Dir                  string               `json:"dir,omitempty"`
	Project              string               `json:"project,omitempty"`
	PersonalHandle       core.Handle          `json:"personal_handle,omitempty"`
	PersonalSessionID    string               `json:"personal_session_id,omitempty"`
	Seat                 core.Seat            `json:"seat,omitempty"`
	For                  int64                `json:"for,omitempty"`
	OwnedAt              time.Time            `json:"owned_at,omitzero"`
	OwnerRev             int64                `json:"owner_rev,omitempty"`
	Taken                map[string]time.Time `json:"taken,omitempty"`
	Crew                 string               `json:"crew,omitempty"`
	Ref                  string               `json:"ref,omitempty"`
	OpenOpID             string               `json:"open_op_id,omitempty"`
	CloseOpID            string               `json:"close_op_id,omitempty"`
	ClosedHandBackSeq    int                  `json:"closed_hand_back_seq,omitempty"`
	ClosedHandBackDigest string               `json:"closed_hand_back_digest,omitempty"`
	State                string               `json:"state"`
	OpenedAt             time.Time            `json:"opened_at,omitzero"`
	ClosedAt             *time.Time           `json:"closed_at,omitempty"`
	UpdatedAt            time.Time            `json:"updated_at"`
	HandBacks            []store.HandBackRef  `json:"hand_backs,omitempty"`
	ReworkSeq            int                  `json:"rework_seq,omitempty"`
	ReworkPending        int                  `json:"rework_pending,omitempty"`
	ReworkPendingToken   string               `json:"rework_pending_token,omitempty"`
	ClosedLinks          []ShownLink          `json:"closed_links,omitempty"`
}

func showLifecycle(lc store.EpicLifecycle) *ShownLifecycle {
	var refs []store.HandBackRef
	for _, r := range lc.HandBacks {
		r.Unknown = nil
		refs = append(refs, r)
	}
	return &ShownLifecycle{
		SessionID: lc.SessionID, Server: lc.Server, Hub: lc.Hub, Name: lc.Name, Dir: lc.Dir,
		Project: lc.Project, PersonalHandle: lc.PersonalHandle, PersonalSessionID: lc.PersonalSessionID, Seat: lc.Seat,
		For: lc.For, OwnedAt: lc.OwnedAt, OwnerRev: lc.OwnerRev, Taken: lc.Taken, Crew: lc.Crew, Ref: lc.Ref, OpenOpID: lc.OpenOpID, CloseOpID: lc.CloseOpID,
		ClosedHandBackSeq: lc.ClosedHandBackSeq, ClosedHandBackDigest: lc.ClosedHandBackDigest,
		State: lc.State, OpenedAt: lc.OpenedAt, ClosedAt: lc.ClosedAt, UpdatedAt: lc.UpdatedAt,
		HandBacks: refs, ReworkSeq: lc.ReworkSeq, ReworkPending: lc.ReworkPending, ReworkPendingToken: lc.ReworkPendingToken, ClosedLinks: showLinks(lc.ClosedLinks),
	}
}

// InboxEntry is a store.HubInboxEntry as `hub inbox` prints it. The two differ
// in their member names alone, so the compiler holds them to the same fields.
type InboxEntry struct {
	Schema               int                   `json:"schema"`
	Seq                  int64                 `json:"seq"`
	At                   time.Time             `json:"at"`
	Epic                 string                `json:"epic"`
	Project              string                `json:"project,omitempty"`
	To                   core.Handle           `json:"to,omitempty"`
	FromSeat             core.Seat             `json:"from_seat,omitempty"`
	ToSeat               core.Seat             `json:"to_seat,omitempty"`
	FromProject          string                `json:"from_project,omitempty"`
	Asked                string                `json:"asked,omitempty"`
	Informs              bool                  `json:"informs,omitempty"`
	OnTheWay             bool                  `json:"on_the_way,omitempty"`
	Reply                string                `json:"reply,omitempty"`
	HubKey               core.HubKey           `json:"hub_key,omitempty"`
	Kind                 string                `json:"kind"`
	MsgID                string                `json:"msg_id,omitempty"`
	Thread               string                `json:"thread,omitempty"`
	Subject              string                `json:"subject,omitempty"`
	HandBackSeq          int                   `json:"hand_back_seq,omitempty"`
	Digest               string                `json:"digest,omitempty"`
	Body                 string                `json:"body,omitempty"`
	Choices              []string              `json:"choices,omitempty"`
	InReplyTo            int64                 `json:"in_reply_to,omitempty"`
	AmendID              string                `json:"amend_id,omitempty"`
	AmendState           string                `json:"amend_state,omitempty"`
	GrantRevision        int                   `json:"grant_revision,omitempty"`
	GrantSHA256          string                `json:"grant_sha256,omitempty"`
	By                   core.Handle           `json:"by"`
	DedupeKey            string                `json:"dedupe_key"`
	Delivery             string                `json:"delivery,omitempty"`
	StoreID              string                `json:"-"`
	Answer               *store.HubInboxAnswer `json:"answer,omitempty"`
	DeliveryState        store.DeliveryState   `json:"-"`
	DeliveryRoutedTo     core.Handle           `json:"-"`
	DeliveryReroutedFrom core.Handle           `json:"-"`
}

// showEntries is entries as printed, never nil.
func showEntries(entries []store.HubInboxEntry) []InboxEntry {
	out := make([]InboxEntry, len(entries))
	for i, x := range entries {
		out[i] = InboxEntry(x)
	}
	return out
}
