package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The record a corex of up to v1.7.0 kept of a doorbell it sent is found by
// its event id, in a file named by the id's hash.
func TestNotificationOfAnOlderVersionIsRead(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	id := "../../evil/event 1"
	if _, ok, err := s.Notification(id); ok || err != nil {
		t.Fatalf("before any: ok=%v err=%v", ok, err)
	}
	dir := filepath.Join(s.P.Extensions(), "notifications")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// sha256 of the event id.
	path := filepath.Join(dir, "9412b0b2fd8b36f3968312a39269de51b97ca9b1206e82428032ea8d2fba23b8.json")
	stored := `{"event_id":"../../evil/event 1","ref":"inbox:42","hub":"/hub","personal":"claude-01","handle":"claude-01","session_id":"session:p","message_id":"m1","at":"1970-01-01T00:01:40Z"}`
	if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	want := Notification{EventID: id, Ref: "inbox:42", Hub: "/hub", Personal: "claude-01", Handle: "claude-01", SessionID: "session:p", MessageID: "m1", At: time.Unix(100, 0).UTC()}
	if got, ok, err := s.Notification(id); err != nil || !ok || got != want {
		t.Fatalf("got %+v ok=%v err=%v, want %+v", got, ok, err, want)
	}
	if _, ok, _ := s.Notification(id + "x"); ok {
		t.Fatal("another event id found the record")
	}
}

// A record that cannot be read is an error, never "not sent": the event
// would be sent twice.
func TestNotifyUnreadableRecordIsAnError(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	if err := os.MkdirAll(s.P.notifications(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.notificationPath("e1"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Notification("e1"); ok || err == nil {
		t.Fatalf("ok=%v err=%v, want an error", ok, err)
	}
}

// LockNotify excludes a second holder until the first lets go.
func TestNotifyLockExcludes(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	unlock, err := s.LockNotify(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if u, err := s.LockNotify(ctx); err == nil {
		u()
		t.Fatal("a second holder took the lock")
	}
	unlock()
	u, err := s.LockNotify(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u()
}
