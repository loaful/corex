package store

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// State an adapter with narrators wrote still reads: Hub inbox rows of the
// retired kinds narrator and reply (with their request_hash), and an open
// op recorded with an orchestrator_block and a narrator_block.
func TestStateWrittenBeforeTheNarratorRetiredStillReads(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	hub := t.TempDir()
	key := core.NewHubKey("unix:///t.sock", hub)
	ctx, now := context.Background(), time.Now()
	for i, kind := range []string{InboxHandBack, "narrator", "reply"} {
		if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:a", HubKey: key, Kind: InboxHandBack, By: "agy-01", DedupeKey: kind + string(rune('0'+i))}, now); err != nil {
			t.Fatal(err)
		}
	}
	// Rewrite the second and third rows as the old adapter wrote them.
	path := s.P.HubInboxPath(hub)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	for i, kind := range []string{"narrator", "reply"} {
		var row map[string]any
		if err := json.Unmarshal(lines[i+1], &row); err != nil {
			t.Fatal(err)
		}
		row["kind"], row["request_hash"], row["body"] = kind, "sha256:old", "an old "+kind+" row"
		if lines[i+1], err = json.Marshal(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, append(bytes.Join(lines, []byte("\n")), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	x, err := s.HubInbox(hub)
	if err != nil || len(x) != 3 || x[1].Kind != "narrator" || x[2].Kind != "reply" || x[2].Body != "an old reply row" || x[2].Seq != 3 {
		t.Fatalf("old inbox rows: %+v %v", x, err)
	}

	op := map[string]any{"kind": EpicOpOpen, "op_id": "op-old", "session_id": "session:a", "personal_handle": "claude-01", "personal_session_id": "session:me",
		"orchestrator_block": "block:o", "narrator_block": "block:n", "state": EpicOpened, "created_at": now, "updated_at": now}
	raw, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	opPath := s.epicOpPath(EpicOpOpen, "op-old")
	if err := os.MkdirAll(filepath.Dir(opPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.EpicOp(EpicOpOpen, "op-old")
	if err != nil || !ok || r.LeadBlock != "block:o" || r.SessionID != "session:a" || r.State != EpicOpened {
		t.Fatalf("an old open op: %+v %v %v", r, ok, err)
	}
}

// A project is a project in every record, and its directory: processes of
// v1.12.0 read and write them beside this one, and its locks are theirs.
func TestTheRecordsOfAProjectKeepTheirNames(t *testing.T) {
	const at = `"2026-12-28T15:00:00Z"`
	for _, c := range []struct {
		into any
		was  string
	}{
		{new(Appointment), `{"desk":{"hub":"/hub","name":"site"},"began":{"at":` + at + `,"by":"claude-01","asked":"one for site"},"repos":[{"dir":"/src/site"}],"since_seq":3}`},
		{new(ProjectOpening), `{"desk":{"hub":"/hub","name":"site"},"state":"opened","at":` + at + `,"covers":4}`},
		{new(TaskTaker), `{"seq":4,"desk":"site","by":"claude-01","at":` + at + `}`},
		{new(HubInboxEntry), `{"schema":1,"seq":4,"at":` + at + `,"epic":"","desk":"site","from_desk":"docs","kind":"message","by":"claude-01","dedupe_key":"k"}`},
		{new(EpicLifecycle), `{"session_id":"session:a","desk":"site","state":"opened","updated_at":` + at + `}`},
		{new(EpicOpRecord), `{"kind":"open","op_id":"o","desk":"site"}`},
		{new(core.Link), `{"personal":{"server":"s","session_id":"session:p"},"desk":"site","epic":{"server":"s","session_id":"session:a"}}`},
		{new(Identity), `{"handle":"claude-01","desk":{"hub":"/hub","name":"site"}}`},
		{new(Lease), `{"handle":"claude-01","holds_desk":true}`},
	} {
		if err := json.Unmarshal([]byte(c.was), c.into); err != nil {
			t.Fatalf("%T: %v", c.into, err)
		}
		b, err := json.Marshal(c.into)
		if err != nil {
			t.Fatal(err)
		}
		var was, now map[string]any
		if json.Unmarshal([]byte(c.was), &was) != nil || json.Unmarshal(b, &now) != nil {
			t.Fatal("not JSON")
		}
		for k, v := range was {
			if !reflect.DeepEqual(now[k], v) {
				t.Errorf("%T: %s is %v, was %v", c.into, k, now[k], v)
			}
		}
		if v := reflect.ValueOf(c.into).Elem().FieldByName("Unknown"); v.IsValid() && v.Len() > 0 {
			t.Errorf("%T no longer knows %s", c.into, v.Bytes())
		}
	}
	p := Paths{Home: "/state"}
	d := core.Project{Hub: "/hub", Name: "site"}
	if got, want := p.appointmentPath(d), filepath.Join(p.Extensions(), "desks", hubDirHash("/hub"), hubDirHash("site"), "appointment.json"); got != want {
		t.Errorf("an appointment is at %s, was at %s", got, want)
	}
}
