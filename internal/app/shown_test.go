package app

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A record is printed whole, under today's names: what v1.12.0 called a desk
// is a project, and what this corex does not know of it is left out.
func TestARecordIsPrintedWholeUnderTodaysNames(t *testing.T) {
	at := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	unknown := []byte(`{"later":true}`)
	hub := core.HubKey("s|/hub")
	key := core.SessionKey{Server: "s", SessionID: "session:p"}
	link := core.Link{Hub: hub, Personal: key, Project: "site", PreferredPersonal: "claude-01", Seat: core.PaneSeat("claude-01"), Epic: key, CreatedBy: "claude-01", CreatedAt: at, OwnedAt: at, OwnerRev: 2, Unknown: unknown}
	lc := store.EpicLifecycle{SessionID: "session:a", Server: "s", Hub: hub, Name: "login", Dir: "/src", Project: "site", PersonalHandle: "claude-01", PersonalSessionID: "session:p", Seat: core.PaneSeat("claude-01"),
		For: 4, OwnedAt: at, OwnerRev: 2, Taken: map[string]time.Time{"site": at}, Crew: "design", Ref: "ext:ref-1", OpenOpID: "o", CloseOpID: "c", ClosedHandBackSeq: 1, ClosedHandBackDigest: "sha256:abcd", State: store.EpicClosed, OpenedAt: at, ClosedAt: &at, UpdatedAt: at,
		HandBacks: []store.HandBackRef{{Seq: 1, At: at, Unknown: unknown}}, ReworkSeq: 1, ReworkPending: 1, ReworkPendingToken: "tok", ClosedLinks: []core.Link{link}, Unknown: unknown}
	entry := store.HubInboxEntry{Schema: 1, Seq: 4, At: at, Epic: "session:a", Project: "site", To: "claude-01", ToSeat: core.PaneSeat("claude-01"), FromSeat: core.PaneSeat("claude-02"), FromProject: "docs", Asked: "a", Informs: true, OnTheWay: true, Reply: "progress", HubKey: hub, Kind: "message",
		MsgID: "m", Thread: "t", Subject: "s", HandBackSeq: 1, Digest: "d", Body: "b", Choices: []string{"x"}, InReplyTo: 3, AmendID: "am-1", AmendState: "proposed", GrantRevision: 2, GrantSHA256: "g",
		By: "claude-01", DedupeKey: "k", Delivery: "tok", StoreID: "store-1", Answer: &store.HubInboxAnswer{Intervention: "lead_question:x", StoreID: "store-1", Seq: 1, Fenced: true, Stopped: new(bool)},
		DeliveryState: store.DeliveryPending, DeliveryRoutedTo: "claude-01", DeliveryReroutedFrom: "claude-02"}
	for _, c := range []struct{ record, shown any }{{link, ShownLink(link)}, {lc, showLifecycle(lc)}, {entry, InboxEntry(entry)}} {
		for v, i := reflect.ValueOf(c.record), 0; i < v.NumField(); i++ {
			if v.Field(i).IsZero() {
				t.Fatalf("%T.%s is not set here, so nothing says that it is printed", c.record, v.Type().Field(i).Name)
			}
		}
		was, err := json.Marshal(c.record)
		if err != nil {
			t.Fatal(err)
		}
		now, err := json.Marshal(c.shown)
		if err != nil {
			t.Fatal(err)
		}
		var want, got any
		renamed := strings.NewReplacer(`"desk":`, `"project":`, `"from_desk":`, `"from_project":`, `"no_open":`, `"informs":`, `,"later":true`, "", `"later":true,`, "").Replace(string(was))
		if json.Unmarshal([]byte(renamed), &want) != nil || json.Unmarshal(now, &got) != nil {
			t.Fatal("not JSON")
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%T is printed as\n%s\nwant\n%s", c.record, now, renamed)
		}
	}
}
